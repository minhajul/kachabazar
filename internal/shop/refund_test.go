package shop

import (
	"fmt"
	"log/slog"
	"net/http"
	"testing"
	"time"

	"kachabazar/internal/fault"
	"kachabazar/internal/httpx"
	"kachabazar/internal/logx"
)

func chargeUntil(t *testing.T, h http.Handler, want int) (string, map[string]string) {
	t.Helper()
	for i := range 50 {
		k := fmt.Sprintf("ord-%d", i)
		if code, body := postKeyed(t, h, "/charge", k, chargeBody(k)); code == want {
			return k, body
		}
	}
	t.Fatalf("never got charge status %d", want)
	return "", nil
}

func refundBody(orderID string) string {
	return fmt.Sprintf(`{"order_id":%q,"amount":85,"currency":"BDT"}`, orderID)
}

func TestRefund(t *testing.T) {
	tests := []struct {
		name         string
		rate         float64
		chargeStatus int
		refunds      int
		wantStatus   string
		wantLogs     map[string]int
	}{
		{"captured refunded once", 0, http.StatusOK, 1, refundStatusRefunded,
			map[string]int{"payment refunded": 1, "duplicate refund ignored": 0, "refund not needed": 0}},
		{"second refund is a duplicate", 0, http.StatusOK, 3, refundStatusRefunded,
			map[string]int{"payment refunded": 1, "duplicate refund ignored": 2}},
		{"declined charge", 1, http.StatusPaymentRequired, 1, refundStatusNothing,
			map[string]int{"payment refunded": 0, "refund not needed": 1}},
		{"unknown key", 0, 0, 1, refundStatusNothing,
			map[string]int{"payment refunded": 0, "refund not needed": 1}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h, logs := paymentsService(t, tt.rate)
			key, charged := "ord-unknown", map[string]string(nil)
			if tt.chargeStatus != 0 {
				key, charged = chargeUntil(t, h, tt.chargeStatus)
			}
			var refundIDs []string
			for range tt.refunds {
				code, body := postKeyed(t, h, "/refund", key, refundBody(key))
				if code != http.StatusOK || body["status"] != tt.wantStatus {
					t.Fatalf("refund = %d %v, want 200 status %s", code, body, tt.wantStatus)
				}
				refundIDs = append(refundIDs, body["refund_id"])
			}
			for _, id := range refundIDs {
				if id != refundIDs[0] {
					t.Errorf("refund ids differ: %v", refundIDs)
				}
				if (tt.wantStatus == refundStatusRefunded) != (id != "") {
					t.Errorf("refund_id %q with status %s", id, tt.wantStatus)
				}
			}
			for msg, want := range tt.wantLogs {
				if got := countMsg(t, logs.String(), msg); got != want {
					t.Errorf("%q logged %d times, want %d:\n%s", msg, got, want, logs)
				}
			}
			if tt.wantStatus != refundStatusRefunded {
				return
			}
			m := findMsg(t, logs.String(), "payment refunded")
			if m["level"] != "INFO" || m["order_id"] != key || m["payment_id"] != charged["payment_id"] ||
				m["refund_id"] != refundIDs[0] || m["amount"] != float64(85) {
				t.Errorf("payment refunded log = %v", m)
			}
			if tt.refunds > 1 {
				d := findMsg(t, logs.String(), "duplicate refund ignored")
				if d["refund_id"] != refundIDs[0] || d["payment_id"] != charged["payment_id"] {
					t.Errorf("duplicate refund log = %v", d)
				}
			}
		})
	}
}

func TestRefundWaitsForChargeInFlight(t *testing.T) {
	var buf syncBuffer
	p := newPayments(Deps{Log: logx.New(&buf, "payments", slog.LevelInfo, logx.JSON), Fault: fault.New(0, 0, 1)})
	mux := http.NewServeMux()
	p.routes(mux)
	h := httpx.Wrap(p.Log, mux)

	e, _ := p.charges.begin("ord-flight")
	type result struct {
		code int
		body map[string]string
	}
	done := make(chan result)
	go func() {
		code, body := postKeyed(t, h, "/refund", "ord-flight", refundBody("ord-flight"))
		done <- result{code, body}
	}()
	select {
	case r := <-done:
		t.Fatalf("refund answered %d %v before the charge settled", r.code, r.body)
	case <-time.After(50 * time.Millisecond):
	}
	p.charges.finish(e, &chargeOutcome{status: http.StatusOK, paymentID: "pay-flight", amount: 85, currency: currency})
	r := <-done
	if r.code != http.StatusOK || r.body["status"] != refundStatusRefunded || r.body["refund_id"] == "" {
		t.Errorf("refund = %d %v, want refunded", r.code, r.body)
	}
	if m := findMsg(t, buf.String(), "payment refunded"); m == nil || m["payment_id"] != "pay-flight" {
		t.Errorf("payment refunded log = %v", m)
	}
}
