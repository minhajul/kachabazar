//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

var (
	kubeContext = env("E2E_KUBE_CONTEXT", "kind-kachabazar")
	appNS       = env("E2E_APP_NAMESPACE", "kachabazar")
	loggingNS   = env("E2E_LOGGING_NAMESPACE", "logging")
	stream      = env("E2E_STREAM", "kachabazar")
	o2Secret    = env("E2E_O2_SECRET", "openobserve-root")
	o2User      string
	o2Password  string
	o2URL       string
	gatewayURL  string
	client      = &http.Client{Timeout: 15 * time.Second}
)

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func TestMain(m *testing.M) {
	o2User = secretKey(o2Secret, "ZO_ROOT_USER_EMAIL")
	o2Password = secretKey(o2Secret, "ZO_ROOT_USER_PASSWORD")
	stopO2, url, err := portForward(loggingNS, "svc/openobserve", 5080)
	if err != nil {
		fmt.Fprintln(os.Stderr, "e2e:", err)
		os.Exit(1)
	}
	o2URL = url
	stopGW, gw, err := portForward(appNS, "svc/gateway", 8080)
	if err != nil {
		stopO2()
		fmt.Fprintln(os.Stderr, "e2e:", err)
		os.Exit(1)
	}
	gatewayURL = gw
	code := m.Run()
	stopGW()
	stopO2()
	os.Exit(code)
}

func kubectl(args ...string) (string, error) {
	out, err := exec.Command("kubectl", append([]string{"--context", kubeContext}, args...)...).CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func secretKey(name, key string) string {
	out, err := kubectl("-n", loggingNS, "get", "secret", name, "-o", "go-template={{index .data \""+key+"\" | base64decode}}")
	if err != nil {
		fmt.Fprintf(os.Stderr, "e2e: reading secret %s/%s: %v: %s\n", name, key, err, out)
		os.Exit(1)
	}
	return out
}

func freePort() int {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		panic(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

func portForward(ns, target string, remote int) (func(), string, error) {
	port := freePort()
	cmd := exec.Command("kubectl", "--context", kubeContext, "-n", ns, "port-forward", target,
		fmt.Sprintf("%d:%d", port, remote))
	if err := cmd.Start(); err != nil {
		return nil, "", err
	}
	stop := func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }
	url := fmt.Sprintf("http://127.0.0.1:%d", port)
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		if resp, err := client.Get(url + "/healthz"); err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return stop, url, nil
			}
		}
		time.Sleep(500 * time.Millisecond)
	}
	stop()
	return nil, "", fmt.Errorf("port-forward to %s/%s not ready", ns, target)
}

func search(t *testing.T, sql string, since time.Time) []map[string]any {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"query": map[string]any{
		"sql": sql, "start_time": since.Add(-time.Minute).UnixMicro(), "end_time": time.Now().Add(time.Minute).UnixMicro(),
		"from": 0, "size": 1000,
	}})
	req, _ := http.NewRequest(http.MethodPost, o2URL+"/api/default/_search", bytes.NewReader(body))
	req.SetBasicAuth(o2User, o2Password)
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		t.Logf("search: %v", err)
		return nil
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var out struct {
		Hits []map[string]any `json:"hits"`
	}
	if resp.StatusCode != http.StatusOK || json.Unmarshal(raw, &out) != nil {
		t.Logf("search %d: %s", resp.StatusCode, raw)
		return nil
	}
	return out.Hits
}

func count(t *testing.T, sql string, since time.Time) int {
	hits := search(t, sql, since)
	if len(hits) == 0 {
		return 0
	}
	for _, v := range hits[0] {
		if n, ok := v.(float64); ok {
			return int(n)
		}
	}
	return 0
}

func eventually(t *testing.T, timeout time.Duration, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %s waiting for %s", timeout, what)
		}
		time.Sleep(3 * time.Second)
	}
}

func post(t *testing.T, path, traceID, body string) (int, []byte) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, gatewayURL+path, strings.NewReader(body))
	if traceID != "" {
		req.Header.Set("X-Trace-Id", traceID)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", path, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, raw
}

func TestTraceAcrossServices(t *testing.T) {
	start := time.Now()
	var traceID string
	for i := 0; i < 30; i++ {
		id := fmt.Sprintf("e2e-%d-%d", start.Unix(), i)
		if code, _ := post(t, "/api/orders", id, `{"user_id":42,"sku":"sku-hilsa","qty":2}`); code == http.StatusCreated {
			traceID = id
			break
		}
	}
	if traceID == "" {
		t.Fatal("no order succeeded in 30 attempts")
	}
	where := fmt.Sprintf(`FROM "%s" WHERE trace_id = '%s' OR log LIKE '%%trace=%s %%'`, stream, traceID, traceID)
	eventually(t, 2*time.Minute, "8 events for trace "+traceID, func() bool {
		return count(t, "SELECT count(*) AS n "+where, start) >= 8
	})
	services := map[string]bool{}
	for _, h := range search(t, "SELECT kubernetes_container_name AS c "+where, start) {
		if c, _ := h["c"].(string); c != "" {
			services[c] = true
		}
	}
	for _, s := range []string{"gateway", "orders", "inventory", "payments"} {
		if !services[s] {
			t.Errorf("trace %s has no %s events (saw %v)", traceID, s, services)
		}
	}
}

func TestStackTracesArriveWhole(t *testing.T) {
	start := time.Now()
	base := fmt.Sprintf(`FROM "%s" WHERE kubernetes_container_name = 'payments'`, stream)
	since := fmt.Sprintf(" AND _timestamp >= %d", start.UnixMicro())
	eventually(t, 4*time.Minute, "3 payments stack traces (is payments ERROR_RATE raised?)", func() bool {
		return count(t, "SELECT count(*) AS n "+base+since+" AND log LIKE 'panic:%' AND log LIKE '%created by %'", start) >= 3
	})
	if n := count(t, "SELECT count(*) AS n "+base+since+
		" AND (log LIKE 'goroutine %' OR log LIKE '%payments.go:%') AND log NOT LIKE 'panic:%'", start); n != 0 {
		t.Errorf("%d stack-trace fragments arrived as separate events", n)
	}
}

func chaos(t *testing.T, n int) string {
	t.Helper()
	for i := 0; i < 20; i++ {
		code, raw := post(t, fmt.Sprintf("/chaos?n=%d", n), "", "")
		if code == http.StatusAccepted {
			var r struct {
				BurstID string `json:"burst_id"`
			}
			_ = json.Unmarshal(raw, &r)
			return r.BurstID
		}
		if code != http.StatusTooManyRequests {
			t.Fatalf("POST /chaos: %d %s", code, raw)
		}
		time.Sleep(3 * time.Second)
	}
	t.Fatal("POST /chaos kept returning 429")
	return ""
}

func TestNoLossThroughOpenObserveOutage(t *testing.T) {
	const n = 5000
	start := time.Now()
	before := chaos(t, n)
	if out, err := kubectl("-n", loggingNS, "scale", "statefulset/openobserve", "--replicas=0"); err != nil {
		t.Fatalf("scale down: %v: %s", err, out)
	}
	restored := false
	defer func() {
		if !restored {
			_, _ = kubectl("-n", loggingNS, "scale", "statefulset/openobserve", "--replicas=1")
		}
	}()
	if out, err := kubectl("-n", loggingNS, "wait", "--for=delete", "pod/openobserve-0", "--timeout=120s"); err != nil {
		t.Fatalf("waiting for openobserve-0 to stop: %v: %s", err, out)
	}
	during := chaos(t, n)
	time.Sleep(30 * time.Second)
	if out, err := kubectl("-n", loggingNS, "scale", "statefulset/openobserve", "--replicas=1"); err != nil {
		t.Fatalf("scale up: %v: %s", err, out)
	}
	restored = true
	if out, err := kubectl("-n", loggingNS, "rollout", "status", "statefulset/openobserve", "--timeout=300s"); err != nil {
		t.Fatalf("openobserve did not come back: %v: %s", err, out)
	}
	stop, url, err := portForward(loggingNS, "svc/openobserve", 5080)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	o2URL = url

	for _, burst := range []string{before, during} {
		sql := fmt.Sprintf(`SELECT count(DISTINCT seq) AS n FROM "%s" WHERE burst_id = '%s'`, stream, burst)
		eventually(t, 5*time.Minute, fmt.Sprintf("%d unique lines of %s", n, burst), func() bool {
			return count(t, sql, start) >= n
		})
		if got := count(t, sql, start); got != n {
			t.Errorf("%s: %d unique seq, want %d", burst, got, n)
		}
	}
}

func probe(t *testing.T, ns, url string) string {
	t.Helper()
	name := fmt.Sprintf("e2e-probe-%d", time.Now().UnixNano()%1_000_000)
	defer kubectl("-n", ns, "delete", "pod", name, "--ignore-not-found", "--wait=false")
	if out, err := kubectl("-n", ns, "run", name, "--restart=Never", "--image=curlimages/curl:8.23.0",
		"--command", "--", "sh", "-c", "curl -s -o /dev/null -m 5 -w '%{http_code}' "+url+" || echo blocked"); err != nil {
		t.Fatalf("probe pod: %v: %s", err, out)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	for ctx.Err() == nil {
		if phase, _ := kubectl("-n", ns, "get", "pod", name, "-o", "jsonpath={.status.phase}"); phase == "Succeeded" || phase == "Failed" {
			out, _ := kubectl("-n", ns, "logs", name)
			return out
		}
		time.Sleep(2 * time.Second)
	}
	t.Fatalf("probe pod %s did not finish", name)
	return ""
}

func TestNetworkPolicies(t *testing.T) {
	cases := []struct {
		name, ns, url string
		allowed       bool
	}{
		{"anyone reaches the gateway", "default", "http://gateway." + appNS + ":8080/healthz", true},
		{"payments only accepts orders", appNS, "http://payments:8080/healthz", false},
		{"inventory only accepts orders", appNS, "http://inventory:8080/healthz", false},
		{"logging only accepts its own namespace", "default", "http://openobserve." + loggingNS + ":5080/healthz", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := probe(t, tc.ns, tc.url)
			reached := strings.HasSuffix(got, "200")
			if reached != tc.allowed {
				t.Errorf("%s from %s: got %q, allowed=%v", tc.url, tc.ns, got, tc.allowed)
			}
		})
	}
}
