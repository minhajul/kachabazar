package shop

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"kachabazar/internal/config"
	"kachabazar/internal/fault"
	"kachabazar/internal/httpx"
	"kachabazar/internal/logx"
	"kachabazar/internal/trace"
)

type keyLog struct {
	mu   sync.Mutex
	keys map[string][]string
}

func (k *keyLog) add(path, key string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.keys == nil {
		k.keys = map[string][]string{}
	}
	k.keys[path] = append(k.keys[path], key)
}

func (k *keyLog) get(path string) []string {
	k.mu.Lock()
	defer k.mu.Unlock()
	return append([]string(nil), k.keys[path]...)
}

type compensationRig struct {
	orders    http.Handler
	orderLogs *syncBuffer
	invLogs   *syncBuffer
	keys      *keyLog
}

func newCompensationRig(t *testing.T, clientTimeout time.Duration, payments http.HandlerFunc) *compensationRig {
	t.Helper()
	rig := &compensationRig{keys: &keyLog{}, orderLogs: &syncBuffer{}}
	invH, invLogs := newService(t, config.Config{Service: config.Inventory}, 0, io.Discard)
	rig.invLogs = invLogs
	inv := httptest.NewServer(invH)
	t.Cleanup(inv.Close)
	pay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rig.keys.add(r.URL.Path, r.Header.Get(idempotencyHeader))
		payments(w, r)
	}))
	t.Cleanup(pay.Close)
	h, err := Handler(Deps{
		Cfg:    config.Config{Service: config.Orders, InventoryURL: inv.URL, PaymentsURL: pay.URL},
		Log:    logx.New(rig.orderLogs, config.Orders, slog.LevelDebug, logx.JSON),
		Client: httpx.NewClient(clientTimeout),
		Fault:  fault.New(0, 0, 1),
	})
	if err != nil {
		t.Fatal(err)
	}
	rig.orders = h
	return rig
}

func (rig *compensationRig) order(ctx context.Context) *httptest.ResponseRecorder {
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/orders", strings.NewReader(`{"user_id":3,"sku":"sku-rice","qty":2}`))
	req.Header.Set(trace.Header, "t-refund")
	rig.orders.ServeHTTP(rr, req.WithContext(ctx))
	return rr
}

func (rig *compensationRig) orderID(t *testing.T) string {
	t.Helper()
	m := findMsg(t, rig.orderLogs.String(), "order received")
	if m == nil {
		t.Fatalf("no order received log:\n%s", rig.orderLogs)
	}
	return m["order_id"].(string)
}

func TestChargeWithUnknownOutcomeIsRefunded(t *testing.T) {
	tests := []struct {
		name          string
		clientTimeout time.Duration
		afterCapture  func(w http.ResponseWriter, r *http.Request, cancelCaller context.CancelFunc)
	}{
		{"connection dropped", 0, func(w http.ResponseWriter, r *http.Request, _ context.CancelFunc) {
			conn, _, err := http.NewResponseController(w).Hijack()
			if err == nil {
				conn.Close()
			}
		}},
		{"client timeout", 300 * time.Millisecond, func(w http.ResponseWriter, r *http.Request, _ context.CancelFunc) {
			<-r.Context().Done()
		}},
		{"caller canceled", 0, func(w http.ResponseWriter, r *http.Request, cancel context.CancelFunc) {
			cancel()
			<-r.Context().Done()
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			payH, payLogs := paymentsService(t, 0)
			rig := newCompensationRig(t, tt.clientTimeout, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/charge" {
					payH.ServeHTTP(w, r)
					return
				}
				payH.ServeHTTP(httptest.NewRecorder(), r)
				tt.afterCapture(w, r, cancel)
			})

			if rr := rig.order(ctx); rr.Code != http.StatusBadGateway {
				t.Fatalf("status = %d, want 502", rr.Code)
			}
			orderID := rig.orderID(t)

			charges, refunds := rig.keys.get("/charge"), rig.keys.get("/refund")
			if len(charges) == 0 || charges[0] != orderID {
				t.Errorf("charge keys %v, want %s", charges, orderID)
			}
			if len(refunds) != 1 || refunds[0] != orderID {
				t.Fatalf("refund keys %v, want [%s]", refunds, orderID)
			}

			captured := findMsg(t, payLogs.String(), "payment captured")
			refunded := findMsg(t, payLogs.String(), "payment refunded")
			if captured == nil || refunded == nil || refunded["payment_id"] != captured["payment_id"] {
				t.Errorf("captured %v, refunded %v:\n%s", captured, refunded, payLogs)
			}
			if got := countMsg(t, payLogs.String(), "payment captured"); got != 1 {
				t.Errorf("captured %d times, want 1", got)
			}
			if got := strings.Count(rig.invLogs.String(), `msg="reservation released"`); got != 1 {
				t.Errorf("inventory released %d reservations, want 1", got)
			}

			var msgs []string
			for _, m := range parseLogs(t, rig.orderLogs.String()) {
				if m["msg"] != "http request" {
					msgs = append(msgs, m["msg"].(string))
				}
				if m["msg"] == "order failed" && m["reason"] != "payments_unreachable" {
					t.Errorf("order failed reason = %v", m["reason"])
				}
				if m["msg"] == "payment refunded" && (m["refund_id"] == "" || m["refund_id"] == nil || m["trace_id"] != "t-refund") {
					t.Errorf("orders payment refunded log = %v", m)
				}
			}
			want := []string{"order received", "downstream call failed", "order failed",
				"stock released", "payment refund requested", "payment refunded"}
			if strings.Join(msgs, "|") != strings.Join(want, "|") {
				t.Errorf("orders log sequence:\n got %v\nwant %v", msgs, want)
			}
		})
	}
}

func TestRefundNotNeededIsLogged(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	payH, _ := paymentsService(t, 0)
	rig := newCompensationRig(t, 0, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/charge" {
			_, _ = io.Copy(io.Discard, r.Body)
			cancel()
			<-r.Context().Done()
			return
		}
		payH.ServeHTTP(w, r)
	})
	rig.order(ctx)
	if m := findMsg(t, rig.orderLogs.String(), "refund not needed"); m == nil || m["order_id"] != rig.orderID(t) {
		t.Errorf("no refund not needed log:\n%s", rig.orderLogs)
	}
}

func TestRefundFailureIsLogged(t *testing.T) {
	rig := newCompensationRig(t, 0, func(w http.ResponseWriter, r *http.Request) {
		conn, _, err := http.NewResponseController(w).Hijack()
		if err == nil {
			conn.Close()
		}
	})
	rig.order(context.Background())
	m := findMsg(t, rig.orderLogs.String(), "refund failed")
	if m == nil || m["level"] != "ERROR" || m["error"] == "" {
		t.Errorf("refund failed log = %v:\n%s", m, rig.orderLogs)
	}
}

func TestDefinitivePaymentFailureIsNotRefunded(t *testing.T) {
	tests := []struct {
		name       string
		status     int
		body       string
		wantStatus int
		wantReason string
	}{
		{"declined", http.StatusPaymentRequired, `{"error":"card_declined"}`, http.StatusPaymentRequired, "card_declined"},
		{"processor crash", http.StatusBadGateway, `{"error":"processor_error"}`, http.StatusBadGateway, "payment_error"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rig := newCompensationRig(t, 0, func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tt.status)
				_, _ = io.WriteString(w, tt.body)
			})
			if rr := rig.order(context.Background()); rr.Code != tt.wantStatus {
				t.Fatalf("status = %d, want %d", rr.Code, tt.wantStatus)
			}
			if got := rig.keys.get("/refund"); len(got) != 0 {
				t.Errorf("refund sent with keys %v", got)
			}
			if got := rig.keys.get("/charge"); len(got) != 1 || got[0] != rig.orderID(t) {
				t.Errorf("charge keys %v, want [%s]", got, rig.orderID(t))
			}
			logs := rig.orderLogs.String()
			if !strings.Contains(logs, `"reason":"`+tt.wantReason+`"`) || !strings.Contains(logs, `"msg":"stock released"`) {
				t.Errorf("orders logs lack reason %s or stock released:\n%s", tt.wantReason, logs)
			}
			if strings.Contains(logs, "payment refund requested") {
				t.Errorf("refund requested after a definitive %d:\n%s", tt.status, logs)
			}
		})
	}
}
