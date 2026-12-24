//go:build e2e

package e2e

import (
	"bytes"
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

	"kachabazar/internal/httpx"
	"kachabazar/internal/trace"
)

var (
	kubeContext = env("E2E_KUBE_CONTEXT", "kind-kachabazar")
	appNS       = env("E2E_APP_NAMESPACE", "kachabazar")
	loggingNS   = env("E2E_LOGGING_NAMESPACE", "logging")
	stream      = env("E2E_STREAM", "kachabazar")
	o2Secret    = env("E2E_O2_SECRET", "openobserve-root")
	probeImage  = env("E2E_PROBE_IMAGE", "curlimages/curl:8.23.0")
	client      = &http.Client{Timeout: 15 * time.Second}

	o2User, o2Password string
	o2, gateway        *forward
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
	o2 = &forward{ns: loggingNS, target: "svc/openobserve", remote: 5080, health: "/healthz"}
	gateway = &forward{ns: appNS, target: "svc/gateway", remote: 8080, health: httpx.HealthPath}
	for _, f := range []*forward{o2, gateway} {
		if err := f.start(); err != nil {
			fmt.Fprintln(os.Stderr, "e2e:", err)
			os.Exit(1)
		}
	}
	code := m.Run()
	o2.stop()
	gateway.stop()
	os.Exit(code)
}

func kubectlCmd(args ...string) *exec.Cmd {
	return exec.Command("kubectl", append([]string{"--context", kubeContext}, args...)...)
}

func kubectl(args ...string) (string, error) {
	out, err := kubectlCmd(args...).CombinedOutput()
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

func waitFor(timeout, every time.Duration, ok func() bool) bool {
	deadline := time.Now().Add(timeout)
	for !ok() {
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(every)
	}
	return true
}

func eventually(t *testing.T, timeout time.Duration, what string, ok func() bool) {
	t.Helper()
	if !waitFor(timeout, 3*time.Second, ok) {
		t.Fatalf("timed out after %s waiting for %s", timeout, what)
	}
}

type forward struct {
	ns, target, health string
	remote             int
	url                string
	cmd                *exec.Cmd
}

func (f *forward) start() error {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	port := l.Addr().(*net.TCPAddr).Port
	l.Close()
	f.cmd = kubectlCmd("-n", f.ns, "port-forward", f.target, fmt.Sprintf("%d:%d", port, f.remote))
	if err := f.cmd.Start(); err != nil {
		return err
	}
	f.url = fmt.Sprintf("http://127.0.0.1:%d", port)
	if !waitFor(60*time.Second, 500*time.Millisecond, func() bool { return f.get(f.health) == http.StatusOK }) {
		f.stop()
		return fmt.Errorf("port-forward to %s/%s not ready", f.ns, f.target)
	}
	return nil
}

func (f *forward) stop() {
	if f.cmd != nil && f.cmd.Process != nil {
		_ = f.cmd.Process.Kill()
		_ = f.cmd.Wait()
	}
}

func (f *forward) restart() error {
	f.stop()
	return f.start()
}

func (f *forward) get(path string) int {
	resp, err := client.Get(f.url + path)
	if err != nil {
		return 0
	}
	resp.Body.Close()
	return resp.StatusCode
}

func search(t *testing.T, sql string, since time.Time) []map[string]any {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"query": map[string]any{
		"sql": sql, "start_time": since.Add(-time.Minute).UnixMicro(), "end_time": time.Now().Add(time.Minute).UnixMicro(),
		"from": 0, "size": 1000,
	}})
	req, _ := http.NewRequest(http.MethodPost, o2.url+"/api/default/_search", bytes.NewReader(body))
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

func scalar(t *testing.T, sql string, since time.Time) int {
	hits := search(t, sql, since)
	if len(hits) == 0 {
		return 0
	}
	n, _ := hits[0]["n"].(float64)
	return int(n)
}

func post(t *testing.T, path, traceID, body string) (int, []byte) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, gateway.url+path, strings.NewReader(body))
	if traceID != "" {
		req.Header.Set(trace.Header, traceID)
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
	t.Parallel()
	start := time.Now()
	var traceID string
	for i := 0; i < 30 && traceID == ""; i++ {
		id := fmt.Sprintf("e2e-%d-%d", start.Unix(), i)
		if code, _ := post(t, "/api/orders", id, `{"user_id":42,"sku":"sku-hilsa","qty":2}`); code == http.StatusCreated {
			traceID = id
		}
	}
	if traceID == "" {
		t.Fatal("no order succeeded in 30 attempts")
	}
	where := fmt.Sprintf(`FROM "%s" WHERE trace_id = '%s' OR log LIKE '%%trace=%s %%'`, stream, traceID, traceID)
	eventually(t, 2*time.Minute, "8 events for trace "+traceID, func() bool {
		return scalar(t, "SELECT count(*) AS n "+where, start) >= 8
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
	t.Parallel()
	start := time.Now()
	where := fmt.Sprintf(`FROM "%s" WHERE kubernetes_container_name = 'payments' AND _timestamp >= %d`, stream, start.UnixMicro())
	eventually(t, 4*time.Minute, "3 payments stack traces", func() bool {
		return scalar(t, "SELECT count(*) AS n "+where+" AND log LIKE 'panic:%' AND log LIKE '%created by %'", start) >= 3
	})
	if n := scalar(t, "SELECT count(*) AS n "+where+" AND (log LIKE 'goroutine %' OR log LIKE '%payments.go:%') AND log NOT LIKE 'panic:%'", start); n != 0 {
		t.Errorf("%d stack-trace fragments arrived as separate events", n)
	}
}

func chaos(t *testing.T, n int) string {
	t.Helper()
	var burst string
	ok := waitFor(time.Minute, 3*time.Second, func() bool {
		code, raw := post(t, fmt.Sprintf("/chaos?n=%d", n), "", "")
		if code == http.StatusAccepted {
			var r struct {
				BurstID string `json:"burst_id"`
			}
			_ = json.Unmarshal(raw, &r)
			burst = r.BurstID
			return true
		}
		if code != http.StatusTooManyRequests {
			t.Fatalf("POST /chaos: %d %s", code, raw)
		}
		return false
	})
	if !ok {
		t.Fatal("POST /chaos kept returning 429")
	}
	return burst
}

func consumerFailures(t *testing.T, f *forward) int {
	t.Helper()
	resp, err := client.Get(f.url + "/api/v1/metrics")
	if err != nil {
		return 0
	}
	defer resp.Body.Close()
	var m struct {
		Output map[string]struct {
			Errors  int `json:"errors"`
			Retries int `json:"retries"`
		} `json:"output"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&m)
	total := 0
	for _, o := range m.Output {
		total += o.Errors + o.Retries
	}
	return total
}

func TestNoLossThroughOpenObserveOutage(t *testing.T) {
	const n = 50000
	start := time.Now()
	consumer := &forward{ns: loggingNS, target: "sts/fluent-bit-consumer", remote: 2020, health: "/"}
	if err := consumer.start(); err != nil {
		t.Fatal(err)
	}
	defer consumer.stop()
	failures := consumerFailures(t, consumer)

	before := chaos(t, n)
	t.Cleanup(func() { _, _ = kubectl("-n", loggingNS, "scale", "statefulset/openobserve", "--replicas=1") })
	if out, err := kubectl("-n", loggingNS, "scale", "statefulset/openobserve", "--replicas=0"); err != nil {
		t.Fatalf("scale down: %v: %s", err, out)
	}
	if out, err := kubectl("-n", loggingNS, "wait", "--for=delete", "pod/openobserve-0", "--timeout=120s"); err != nil {
		t.Fatalf("waiting for openobserve-0 to stop: %v: %s", err, out)
	}
	during := chaos(t, n)
	eventually(t, 2*time.Minute, "the consumer to fail deliveries to OpenObserve", func() bool {
		return consumerFailures(t, consumer) > failures
	})
	if out, err := kubectl("-n", loggingNS, "scale", "statefulset/openobserve", "--replicas=1"); err != nil {
		t.Fatalf("scale up: %v: %s", err, out)
	}
	if out, err := kubectl("-n", loggingNS, "rollout", "status", "statefulset/openobserve", "--timeout=300s"); err != nil {
		t.Fatalf("openobserve did not come back: %v: %s", err, out)
	}
	if err := o2.restart(); err != nil {
		t.Fatal(err)
	}

	for _, burst := range []string{before, during} {
		sql := fmt.Sprintf(`SELECT count(DISTINCT seq) AS n FROM "%s" WHERE burst_id = '%s'`, stream, burst)
		eventually(t, 5*time.Minute, fmt.Sprintf("%d unique lines of %s", n, burst), func() bool {
			return scalar(t, sql, start) >= n
		})
	}
}

func probe(t *testing.T, ns, url string) string {
	t.Helper()
	name := fmt.Sprintf("e2e-probe-%d", time.Now().UnixNano()%1_000_000_000)
	t.Cleanup(func() { _, _ = kubectl("-n", ns, "delete", "pod", name, "--ignore-not-found", "--wait=false") })
	if out, err := kubectl("-n", ns, "run", name, "--restart=Never", "--image="+probeImage,
		"--command", "--", "sh", "-c", "curl -s -o /dev/null --connect-timeout 3 -m 5 -w '%{http_code}' "+url+" || echo blocked"); err != nil {
		t.Fatalf("probe pod: %v: %s", err, out)
	}
	eventually(t, 90*time.Second, "probe pod "+name, func() bool {
		phase, _ := kubectl("-n", ns, "get", "pod", name, "-o", "jsonpath={.status.phase}")
		return phase == "Succeeded" || phase == "Failed"
	})
	out, _ := kubectl("-n", ns, "logs", name)
	return out
}

func TestNetworkPolicies(t *testing.T) {
	health := httpx.HealthPath
	cases := []struct {
		name, ns, url string
		allowed       bool
	}{
		{"anyone reaches the gateway", "default", "http://gateway." + appNS + ":8080" + health, true},
		{"payments only accepts orders", appNS, "http://payments:8080" + health, false},
		{"inventory only accepts orders", appNS, "http://inventory:8080" + health, false},
		{"logging only accepts its own namespace", "default", "http://openobserve." + loggingNS + ":5080/healthz", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := probe(t, tc.ns, tc.url)
			if reached := strings.HasSuffix(got, "200"); reached != tc.allowed {
				t.Errorf("%s from %s: got %q, allowed=%v", tc.url, tc.ns, got, tc.allowed)
			}
		})
	}
}
