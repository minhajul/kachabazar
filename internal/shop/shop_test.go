package shop

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"

	"kachabazar/internal/config"
	"kachabazar/internal/fault"
	"kachabazar/internal/httpx"
	"kachabazar/internal/logx"
	"kachabazar/internal/trace"
)

// syncBuffer is a goroutine-safe bytes.Buffer for capturing logs.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

type stack struct {
	gateway *httptest.Server
	logs    map[string]*syncBuffer // per-service captured stdout
	stderr  *syncBuffer            // payments' stack traces
}

// newService builds one service's handler wired exactly like main does,
// logging (at debug) into a buffer. stderr receives payments' stack traces.
func newService(t *testing.T, cfg config.Config, rate float64, stderr io.Writer) (http.Handler, *syncBuffer) {
	t.Helper()
	buf := &syncBuffer{}
	h, err := Handler(Deps{
		Cfg:    cfg,
		Log:    logx.New(buf, cfg.Service, slog.LevelDebug, LogFormat(cfg.Service)),
		Client: httpx.NewClient(0),
		Fault:  fault.New(rate, 0, 1),
		Stderr: stderr,
	})
	if err != nil {
		t.Fatal(err)
	}
	return h, buf
}

// startStack wires four in-process services together. rates sets ERROR_RATE per service.
func startStack(t *testing.T, rates map[string]float64) *stack {
	t.Helper()
	s := &stack{logs: map[string]*syncBuffer{}, stderr: &syncBuffer{}}
	start := func(svc string, cfg config.Config) *httptest.Server {
		cfg.Service = svc
		h, buf := newService(t, cfg, rates[svc], s.stderr)
		s.logs[svc] = buf
		srv := httptest.NewServer(h)
		t.Cleanup(srv.Close)
		return srv
	}
	inv := start(config.Inventory, config.Config{})
	pay := start(config.Payments, config.Config{})
	ord := start(config.Orders, config.Config{InventoryURL: inv.URL, PaymentsURL: pay.URL})
	s.gateway = start(config.Gateway, config.Config{OrdersURL: ord.URL})
	return s
}

func (s *stack) order(t *testing.T, traceID, body string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, s.gateway.URL+"/api/orders", strings.NewReader(body))
	if traceID != "" {
		req.Header.Set(trace.Header, traceID)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func TestTracePropagatesAcrossAllServices(t *testing.T) {
	tests := []struct {
		name    string
		inbound string // X-Trace-Id sent by the client ("" = gateway generates)
	}{
		{"client supplied", "e2e-trace-42"},
		{"gateway generated", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := startStack(t, nil)
			resp := s.order(t, tt.inbound, `{"user_id":7,"sku":"sku-coffee","qty":2}`)
			if resp.StatusCode != http.StatusCreated {
				t.Fatalf("status = %d, want 201", resp.StatusCode)
			}
			id := resp.Header.Get(trace.Header)
			if tt.inbound != "" && id != tt.inbound {
				t.Fatalf("trace = %q, want %q", id, tt.inbound)
			}
			if id == "" {
				t.Fatal("no trace id in response")
			}
			for _, svc := range []string{"gateway", "orders", "payments"} {
				if !strings.Contains(s.logs[svc].String(), `"trace_id":"`+id+`"`) {
					t.Errorf("%s logs lack trace_id %s:\n%s", svc, id, s.logs[svc])
				}
			}
			if !strings.Contains(s.logs["inventory"].String(), "trace="+id+" ") {
				t.Errorf("inventory logs lack trace=%s:\n%s", id, s.logs["inventory"])
			}
		})
	}
}

func TestOrderOutcomes(t *testing.T) {
	tests := []struct {
		name       string
		rates      map[string]float64
		body       string
		wantStatus int
		wantLog    string // substring expected in orders logs
	}{
		{"confirmed", nil, `{"sku":"sku-rice","qty":1}`, 201, `"msg":"order confirmed"`},
		{"validation", nil, `{"sku":"sku-rice","qty":0}`, 400, `"reason":"validation_failed"`},
		{"unknown sku", nil, `{"sku":"sku-durian","qty":1}`, 404, `"reason":"unknown_sku"`},
		{"out of stock", map[string]float64{"inventory": 1}, `{"sku":"sku-tea","qty":1}`, 409, `"reason":"out_of_stock"`},
		{"orders internal", map[string]float64{"orders": 1}, `{"sku":"sku-tea","qty":1}`, 500, `"reason":"db_write_timeout"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := startStack(t, tt.rates)
			resp := s.order(t, "", tt.body)
			if resp.StatusCode != tt.wantStatus {
				t.Fatalf("status = %d, want %d", resp.StatusCode, tt.wantStatus)
			}
			if !strings.Contains(s.logs["orders"].String(), tt.wantLog) {
				t.Errorf("orders logs lack %s:\n%s", tt.wantLog, s.logs["orders"])
			}
		})
	}
}

func TestDownstreamNetworkFailureIsLogged(t *testing.T) {
	h, buf := newService(t, config.Config{Service: config.Orders,
		InventoryURL: "http://127.0.0.1:1", PaymentsURL: "http://127.0.0.1:1"}, 0, io.Discard)
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/orders", strings.NewReader(`{"sku":"sku-rice","qty":1}`)))
	if rr.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", rr.Code)
	}
	var found bool
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		var m map[string]any
		_ = json.Unmarshal([]byte(line), &m)
		if m["msg"] == "downstream call failed" && m["target"] == "inventory" && m["level"] == "ERROR" && m["error"] != "" {
			found = true
		}
	}
	if !found {
		t.Errorf("no downstream error log:\n%s", buf.String())
	}
}

// goMultiline mirrors Fluent Bit's built-in "go" multiline parser
// (src/multiline/flb_ml_parser_go.c, v5.2.1). Each rule: from-states, regex, to-state.
var goMultiline = []struct {
	from []string
	re   *regexp.Regexp
	to   string
}{
	{[]string{"start_state"}, regexp.MustCompile(`\bpanic: `), "go_after_panic"},
	{[]string{"start_state"}, regexp.MustCompile(`http: panic serving`), "go_goroutine"},
	{[]string{"go_after_panic"}, regexp.MustCompile(`^$`), "go_goroutine"},
	{[]string{"go_after_panic", "go_after_signal", "go_frame_1"}, regexp.MustCompile(`^$`), "go_goroutine"},
	{[]string{"go_after_panic"}, regexp.MustCompile(`^\[signal `), "go_after_signal"},
	{[]string{"go_goroutine"}, regexp.MustCompile(`^goroutine \d+ \[[^\]]+\]:$`), "go_frame_1"},
	{[]string{"go_frame_1"}, regexp.MustCompile(`^(?:[^\s.:]+\.)*[^\s.():]+\(|^created by `), "go_frame_2"},
	{[]string{"go_frame_2"}, regexp.MustCompile(`^\s`), "go_frame_1"},
}

// groupGoMultiline returns how many events the lines would become.
func groupGoMultiline(lines []string) int {
	events, state := 0, ""
	for _, line := range lines {
		next := ""
		if state != "" {
			for _, r := range goMultiline {
				for _, f := range r.from {
					if f == state && r.re.MatchString(line) && next == "" {
						next = r.to
					}
				}
			}
		}
		if next != "" { // continuation
			state = next
			continue
		}
		events++ // new event; does it start a multiline?
		state = ""
		for _, r := range goMultiline {
			if r.from[0] == "start_state" && r.re.MatchString(line) {
				state = r.to
				break
			}
		}
	}
	return events
}

func TestPanicTraceIsOneGoMultilineEvent(t *testing.T) {
	msg, stack := simulateProcessorCrash("ord-test")
	if !strings.Contains(msg, "nil pointer dereference") {
		t.Fatalf("unexpected panic message %q", msg)
	}
	out := string(formatPanic(msg, stack))
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	if len(lines) < 10 {
		t.Fatalf("stack trace suspiciously short (%d lines):\n%s", len(lines), out)
	}
	if got := groupGoMultiline(lines); got != 1 {
		t.Errorf("Fluent Bit go parser would split this into %d events, want 1:\n%s", got, out)
	}
	// Sanity check the simulator: a JSON line after the trace is a separate event.
	if got := groupGoMultiline(append(lines, `{"level":"INFO"}`)); got != 2 {
		t.Errorf("simulator grouped trailing JSON line: %d events", got)
	}
}

func TestPaymentsCrashWritesStackToStderr(t *testing.T) {
	// ERROR_RATE=1 → every charge fails; with seed 1 we get both outcomes over a few calls.
	s := startStack(t, map[string]float64{"payments": 1})
	codes := map[int]int{}
	for range 20 {
		resp := s.order(t, "", `{"sku":"sku-mango","qty":1}`)
		codes[resp.StatusCode]++
	}
	if codes[http.StatusPaymentRequired] == 0 || codes[http.StatusBadGateway] == 0 {
		t.Fatalf("expected both 402 and 502 outcomes, got %v", codes)
	}
	if !strings.Contains(s.stderr.String(), "goroutine ") || !strings.Contains(s.stderr.String(), "panic: ") {
		t.Errorf("no stack trace on stderr:\n%s", s.stderr)
	}
	for _, want := range []string{`"msg":"card declined"`, `"msg":"payment processor crashed"`} {
		if !strings.Contains(s.logs["payments"].String(), want) {
			t.Errorf("payments logs lack %s", want)
		}
	}
}

// TestJSONFieldTypesAreStable drives mixed traffic and checks that every JSON
// field keeps a single type across all lines. Log stores infer column types,
// so an int/float/string flip (e.g. duration_ms 12 vs 12.5) breaks queries.
func TestJSONFieldTypesAreStable(t *testing.T) {
	s := startStack(t, map[string]float64{"payments": 0.5, "inventory": 0.2, "gateway": 0.2})
	for i := range 40 {
		s.order(t, "", fmt.Sprintf(`{"user_id":%d,"sku":%q,"qty":%d}`, i, skus[i%len(skus)], 1+i%3))
		resp, err := http.Get(s.gateway.URL + fmt.Sprintf("/api/users/%d", i*40))
		if err == nil {
			resp.Body.Close()
		}
	}
	s.order(t, "", `{"sku":"sku-rice","qty":0}`)
	s.order(t, "", `not json`)

	kind := func(v any) string {
		switch v := v.(type) {
		case json.Number:
			if strings.ContainsAny(v.String(), ".eE") {
				return "float"
			}
			return "int"
		case string:
			return "string"
		case bool:
			return "bool"
		default:
			return fmt.Sprintf("%T", v)
		}
	}
	seen := map[string]string{}
	for _, svc := range []string{"gateway", "orders", "payments"} {
		for _, line := range strings.Split(strings.TrimSpace(s.logs[svc].String()), "\n") {
			dec := json.NewDecoder(strings.NewReader(line))
			dec.UseNumber()
			var m map[string]any
			if err := dec.Decode(&m); err != nil {
				t.Fatalf("%s: bad JSON line %q", svc, line)
			}
			for k, v := range m {
				if prev, ok := seen[k]; ok && prev != kind(v) {
					t.Errorf("field %q is %s in one line and %s in another (%s: %s)", k, prev, kind(v), svc, line)
				}
				seen[k] = kind(v)
			}
		}
	}
	if seen["duration_ms"] != "float" {
		t.Errorf("duration_ms should be a float, got %q", seen["duration_ms"])
	}
}

func TestChaosParameters(t *testing.T) {
	tests := []struct {
		query string
		want  int
	}{
		{"", http.StatusAccepted},
		{"?n=5", http.StatusAccepted},
		{"?n=5&rps=100", http.StatusAccepted},
		{"?n=5&rps=1000000", http.StatusAccepted},
		{"?n=0", http.StatusBadRequest},
		{"?n=-3", http.StatusBadRequest},
		{"?n=abc", http.StatusBadRequest},
		// These used to reach time.NewTicker with a non-positive interval and
		// crash the whole process from the burst goroutine.
		{"?n=5&rps=1e10", http.StatusBadRequest},
		{"?n=5&rps=Inf", http.StatusBadRequest},
		{"?n=5&rps=NaN", http.StatusBadRequest},
		{"?n=5&rps=1e-12", http.StatusBadRequest},
		{"?n=5&rps=-1", http.StatusBadRequest},
		{"?n=5&rps=fast", http.StatusBadRequest},
	}
	for _, tt := range tests {
		t.Run(tt.query, func(t *testing.T) {
			h, _ := newService(t, config.Config{Service: config.Gateway}, 0, io.Discard)
			rr := httptest.NewRecorder()
			h.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/chaos"+tt.query, nil))
			if rr.Code != tt.want {
				t.Errorf("POST /chaos%s = %d, want %d (%s)", tt.query, rr.Code, tt.want, rr.Body)
			}
		})
	}
}

func TestChaosConcurrencyLimit(t *testing.T) {
	h, logs := newService(t, config.Config{Service: config.Gateway}, 0, io.Discard)
	post := func(q string) int {
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/chaos"+q, nil))
		return rr.Code
	}
	// Slow bursts (1 line/s) hold their slots for the rest of the test.
	for i := range maxConcurrentBursts {
		if got := post("?n=1000&rps=1"); got != http.StatusAccepted {
			t.Fatalf("burst %d: status %d, want 202", i+1, got)
		}
	}
	if got := post("?n=5"); got != http.StatusTooManyRequests {
		t.Fatalf("burst over the limit: status %d, want 429", got)
	}
	if !strings.Contains(logs.String(), `"reason":"too_many_bursts"`) {
		t.Errorf("rejection not logged:\n%s", logs)
	}
}

func TestChaosSlotFreedWhenBurstEnds(t *testing.T) {
	g := newGateway(Deps{Log: logx.New(io.Discard, "gateway", slog.LevelInfo, logx.JSON), Fault: fault.New(0, 0, 1)})
	for range 3 * maxConcurrentBursts { // more bursts than slots, run one after another
		g.bursts <- struct{}{}
		g.emitBurst(context.Background(), "b", 3, 0)
	}
	if len(g.bursts) != 0 {
		t.Errorf("%d burst slots still held after all bursts finished", len(g.bursts))
	}
}

func TestPickWeighted(t *testing.T) {
	mix := []loadAction{{name: "a", weight: 2}, {name: "b", weight: 3}, {name: "c", weight: 5}}
	tests := []struct {
		roll int
		want string
	}{
		{0, "a"}, {1, "a"}, {2, "b"}, {4, "b"}, {5, "c"}, {9, "c"}, {99, "c"},
	}
	for _, tt := range tests {
		if got := pickWeighted(mix, tt.roll).name; got != tt.want {
			t.Errorf("roll %d → %s, want %s", tt.roll, got, tt.want)
		}
	}
	if totalWeight(loadMix) != 100 {
		t.Errorf("loadMix weights sum to %d, want 100", totalWeight(loadMix))
	}
}
