package shop

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"kachabazar/internal/config"
)

type logLine map[string]any

func parseLogs(t *testing.T, raw string) []logLine {
	t.Helper()
	var out []logLine
	for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
		if line == "" {
			continue
		}
		var m logLine
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("bad log line %q: %v", line, err)
		}
		out = append(out, m)
	}
	return out
}

func countMsg(t *testing.T, raw, msg string) int {
	t.Helper()
	n := 0
	for _, m := range parseLogs(t, raw) {
		if m["msg"] == msg {
			n++
		}
	}
	return n
}

func findMsg(t *testing.T, raw, msg string) logLine {
	t.Helper()
	for _, m := range parseLogs(t, raw) {
		if m["msg"] == msg {
			return m
		}
	}
	return nil
}

func postKeyed(t *testing.T, h http.Handler, path, key, body string) (int, map[string]string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	if key != "" {
		req.Header.Set(idempotencyHeader, key)
	}
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	var out map[string]string
	_ = json.Unmarshal(rr.Body.Bytes(), &out)
	return rr.Code, out
}

func chargeBody(orderID string) string {
	return fmt.Sprintf(`{"order_id":%q,"user_id":1,"amount":85,"currency":"BDT"}`, orderID)
}

func paymentsService(t *testing.T, rate float64) (http.Handler, *syncBuffer) {
	t.Helper()
	return newService(t, config.Config{Service: config.Payments}, rate, io.Discard)
}

func TestDuplicateChargeReturnsStoredOutcome(t *testing.T) {
	tests := []struct {
		name       string
		rate       float64
		wantStatus int
		processMsg string
	}{
		{"captured", 0, http.StatusOK, "payment captured"},
		{"declined", 1, http.StatusPaymentRequired, "card declined"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h, logs := paymentsService(t, tt.rate)
			key, first := "", map[string]string(nil)
			for i := range 50 {
				k := fmt.Sprintf("ord-%d", i)
				code, body := postKeyed(t, h, "/charge", k, chargeBody(k))
				if code == tt.wantStatus {
					key, first = k, body
					break
				}
			}
			if key == "" {
				t.Fatalf("never got status %d", tt.wantStatus)
			}
			processed := countMsg(t, logs.String(), tt.processMsg)

			code, again := postKeyed(t, h, "/charge", key, chargeBody(key))
			if code != tt.wantStatus {
				t.Fatalf("duplicate status = %d, want %d", code, tt.wantStatus)
			}
			if again["payment_id"] != first["payment_id"] || again["error"] != first["error"] {
				t.Errorf("duplicate body %v, first body %v", again, first)
			}
			if got := countMsg(t, logs.String(), tt.processMsg); got != processed {
				t.Errorf("%q logged %d times after duplicate, want %d", tt.processMsg, got, processed)
			}
			dup := findMsg(t, logs.String(), "duplicate charge ignored")
			if dup == nil || dup["order_id"] != key || dup["payment_id"] != first["payment_id"] {
				t.Errorf("duplicate log = %v, want order_id %s payment_id %q", dup, key, first["payment_id"])
			}
		})
	}
}

func TestCrashedChargeIsRetried(t *testing.T) {
	h, logs := paymentsService(t, 1)
	key := ""
	for i := range 50 {
		k := fmt.Sprintf("ord-%d", i)
		if code, _ := postKeyed(t, h, "/charge", k, chargeBody(k)); code == http.StatusBadGateway {
			key = k
			break
		}
	}
	if key == "" {
		t.Fatal("never got a processor crash")
	}
	attempts := func() int {
		return countMsg(t, logs.String(), "card declined") + countMsg(t, logs.String(), "payment processor crashed")
	}
	before := attempts()
	postKeyed(t, h, "/charge", key, chargeBody(key))
	if got := attempts(); got != before+1 {
		t.Errorf("retry after crash processed %d times, want 1", got-before)
	}
	if countMsg(t, logs.String(), "duplicate charge ignored") != 0 {
		t.Errorf("crash outcome was stored:\n%s", logs)
	}
}

func TestChargeWithoutKeyIsNotDeduplicated(t *testing.T) {
	h, logs := paymentsService(t, 0)
	_, a := postKeyed(t, h, "/charge", "", chargeBody("ord-x"))
	_, b := postKeyed(t, h, "/charge", "", chargeBody("ord-x"))
	if a["payment_id"] == "" || a["payment_id"] == b["payment_id"] {
		t.Errorf("payment ids %q and %q, want two distinct captures", a["payment_id"], b["payment_id"])
	}
	if got := countMsg(t, logs.String(), "payment captured"); got != 2 {
		t.Errorf("captured %d times, want 2", got)
	}
}

func TestConcurrentDuplicateChargesCaptureOnce(t *testing.T) {
	h, logs := paymentsService(t, 0)
	const n = 32
	ids := make([]string, n)
	codes := make([]int, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			code, body := postKeyed(t, h, "/charge", "ord-same", chargeBody("ord-same"))
			codes[i], ids[i] = code, body["payment_id"]
		}()
	}
	wg.Wait()
	for i := range n {
		if codes[i] != http.StatusOK || ids[i] != ids[0] {
			t.Fatalf("request %d: status %d payment_id %q, want 200 %q", i, codes[i], ids[i], ids[0])
		}
	}
	if got := countMsg(t, logs.String(), "payment captured"); got != 1 {
		t.Errorf("captured %d times, want 1", got)
	}
	if got := countMsg(t, logs.String(), "duplicate charge ignored"); got != n-1 {
		t.Errorf("logged %d duplicates, want %d", got, n-1)
	}
}

func TestIdempotencyStoreEvictsOldestFirst(t *testing.T) {
	s := newIdempotencyStore(3)
	for i := range 5 {
		e, owner := s.begin(fmt.Sprintf("k%d", i))
		if !owner {
			t.Fatalf("k%d: not owner on first use", i)
		}
		s.finish(e, &chargeOutcome{status: http.StatusOK})
	}
	if got := s.size(); got != 3 {
		t.Fatalf("size = %d, want 3", got)
	}
	tests := []struct {
		key       string
		wantOwner bool
	}{
		{"k4", false},
		{"k3", false},
		{"k2", false},
		{"k0", true},
	}
	for _, tt := range tests {
		if _, owner := s.begin(tt.key); owner != tt.wantOwner {
			t.Errorf("begin(%s) owner = %v, want %v", tt.key, owner, tt.wantOwner)
		}
	}
	if got := s.size(); got != 3 {
		t.Errorf("size after re-insert = %d, want 3", got)
	}
}

func TestIdempotencyStoreEvictedPendingEntryStillSettles(t *testing.T) {
	s := newIdempotencyStore(1)
	pending, _ := s.begin("a")
	s.begin("b")
	done := make(chan *chargeOutcome)
	go func() {
		out, _ := s.wait(context.Background(), pending)
		done <- out
	}()
	s.finish(pending, &chargeOutcome{status: http.StatusOK, paymentID: "pay-a"})
	if out := <-done; out == nil || out.paymentID != "pay-a" {
		t.Errorf("waiter got %v, want pay-a", out)
	}
	if got := s.size(); got != 1 {
		t.Errorf("size = %d, want 1", got)
	}
}

func TestIdempotencyStoreConcurrentUse(t *testing.T) {
	const maxKeys, keys, workers = 8, 64, 16
	s := newIdempotencyStore(maxKeys)
	var wg sync.WaitGroup
	for w := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range keys {
				key := fmt.Sprintf("k%d", (i+w)%keys)
				e, owner := s.begin(key)
				if owner {
					if i%5 == 0 {
						s.finish(e, nil)
					} else {
						s.finish(e, &chargeOutcome{status: http.StatusOK, paymentID: "pay-" + key})
					}
					continue
				}
				out, err := s.wait(context.Background(), e)
				if err != nil {
					t.Error(err)
					return
				}
				if out != nil && out.paymentID != "pay-"+key {
					t.Errorf("key %s returned payment %s", key, out.paymentID)
				}
				if n := s.size(); n > maxKeys {
					t.Errorf("size %d exceeds bound %d", n, maxKeys)
				}
			}
		}()
	}
	wg.Wait()
	if n := s.size(); n > maxKeys {
		t.Errorf("size %d exceeds bound %d", n, maxKeys)
	}
}
