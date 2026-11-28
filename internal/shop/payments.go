package shop

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"runtime/debug"
	"time"

	"kachabazar/internal/fault"
	"kachabazar/internal/httpx"
	"kachabazar/internal/trace"
)

type payments struct {
	Deps
	charges *idempotencyStore
}

func newPayments(d Deps) *payments {
	return &payments{Deps: d, charges: newIdempotencyStore(maxIdempotencyKeys)}
}

func (p *payments) routes(mux *http.ServeMux) {
	mux.HandleFunc("POST /charge", p.charge)
	mux.HandleFunc("POST /refund", p.refund)
}

var cardBrands = []string{"visa", "mastercard", "amex", "bkash", "nagad"}
var declineReasons = []string{"insufficient_funds", "do_not_honor", "expired_card", "suspected_fraud"}

func (p *payments) charge(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var in chargeRequest
	if err := httpx.DecodeJSON(w, r, &in); err != nil || in.Amount <= 0 {
		p.Log.WarnContext(ctx, "invalid charge request", "order_id", in.OrderID, "amount", in.Amount)
		httpx.Error(w, http.StatusBadRequest, "bad_request", "positive amount required")
		return
	}
	key := r.Header.Get(idempotencyHeader)
	if key == "" {
		writeCharge(w, p.process(ctx, in))
		return
	}
	for {
		e, owner := p.charges.begin(key)
		if owner {
			out := p.process(ctx, in)
			if out.status == http.StatusBadGateway {
				p.charges.finish(e, nil)
			} else {
				p.charges.finish(e, &out)
			}
			writeCharge(w, out)
			return
		}
		prev, err := p.charges.wait(ctx, e)
		if err != nil {
			httpx.Error(w, http.StatusConflict, "charge_in_progress", "a charge with this key is in progress")
			return
		}
		if prev != nil {
			p.Log.InfoContext(ctx, "duplicate charge ignored", "order_id", in.OrderID, "payment_id", prev.paymentID)
			writeCharge(w, *prev)
			return
		}
	}
}

func (p *payments) process(ctx context.Context, in chargeRequest) chargeOutcome {
	brand := fault.Pick(p.Fault, cardBrands)
	last4 := fmt.Sprintf("%04d", p.Fault.IntN(10000))
	waited := p.Fault.Sleep(ctx)

	if p.Fault.Fail() {
		if p.Fault.Chance(0.5) {
			p.Log.WarnContext(ctx, "card declined", "order_id", in.OrderID, "amount", in.Amount,
				"currency", in.Currency, "card_brand", brand, "card_last4", last4,
				"decline_reason", fault.Pick(p.Fault, declineReasons))
			return chargeOutcome{status: http.StatusPaymentRequired}
		}

		msg, stack := simulateProcessorCrash(in.OrderID)
		_, _ = p.Stderr.Write(formatPanic(msg, stack))
		p.Log.ErrorContext(ctx, "payment processor crashed", "order_id", in.OrderID,
			"amount", in.Amount, "currency", in.Currency, "card_brand", brand,
			"error", msg, "stack_trace", "stderr")
		return chargeOutcome{status: http.StatusBadGateway}
	}

	paymentID := "pay-" + trace.NewID()[:12]
	p.Log.InfoContext(ctx, "payment captured", "order_id", in.OrderID, "payment_id", paymentID,
		"amount", in.Amount, "currency", in.Currency, "card_brand", brand, "card_last4", last4,
		"processor_ms", httpx.Millis(waited))
	return chargeOutcome{status: http.StatusOK, paymentID: paymentID, amount: in.Amount, currency: in.Currency}
}

func writeCharge(w http.ResponseWriter, out chargeOutcome) {
	switch out.status {
	case http.StatusOK:
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"payment_id": out.paymentID, "status": "captured"})
	case http.StatusPaymentRequired:
		httpx.Error(w, http.StatusPaymentRequired, "card_declined", "card was declined")
	default:
		httpx.Error(w, http.StatusBadGateway, "processor_error", "payment processor failure")
	}
}

type refundRequest struct {
	OrderID  string  `json:"order_id"`
	Amount   float64 `json:"amount"`
	Currency string  `json:"currency"`
}

type refundResponse struct {
	RefundID string `json:"refund_id,omitempty"`
	Status   string `json:"status"`
}

const (
	refundStatusRefunded = "refunded"
	refundStatusNothing  = "nothing_to_refund"
)

func (p *payments) refund(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var in refundRequest
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		p.Log.WarnContext(ctx, "invalid refund request", "order_id", in.OrderID)
		httpx.Error(w, http.StatusBadRequest, "bad_request", "request body must be JSON")
		return
	}
	key := r.Header.Get(idempotencyHeader)
	if key == "" {
		key = in.OrderID
	}
	if key == "" {
		p.Log.WarnContext(ctx, "invalid refund request", "order_id", in.OrderID)
		httpx.Error(w, http.StatusBadRequest, "bad_request", idempotencyHeader+" or order_id required")
		return
	}
	e, err := p.charges.settled(ctx, key)
	if err != nil {
		httpx.Error(w, http.StatusConflict, "charge_in_progress", "a charge with this key is in progress")
		return
	}
	out, res := p.charges.refund(e, func() string { return "ref-" + trace.NewID()[:12] })
	switch res {
	case refundIssued:
		p.Log.InfoContext(ctx, "payment refunded", "order_id", key, "payment_id", out.paymentID,
			"refund_id", out.refundID, "amount", out.amount, "currency", out.currency)
		httpx.WriteJSON(w, http.StatusOK, refundResponse{RefundID: out.refundID, Status: refundStatusRefunded})
	case refundDuplicate:
		p.Log.InfoContext(ctx, "duplicate refund ignored", "order_id", key, "payment_id", out.paymentID,
			"refund_id", out.refundID)
		httpx.WriteJSON(w, http.StatusOK, refundResponse{RefundID: out.refundID, Status: refundStatusRefunded})
	default:
		p.Log.InfoContext(ctx, "refund not needed", "order_id", key)
		httpx.WriteJSON(w, http.StatusOK, refundResponse{Status: refundStatusNothing})
	}
}

func formatPanic(msg string, stack []byte) []byte {
	var b bytes.Buffer
	fmt.Fprintf(&b, "panic: %s [recovered]\n", msg)
	fmt.Fprintf(&b, "[signal SIGSEGV: segmentation violation code=0x1 addr=0x0 pc=0x%x]\n\n", 0x4a0000+time.Now().Nanosecond()%0xffff)
	b.Write(stack)
	if !bytes.HasSuffix(stack, []byte("\n")) {
		b.WriteByte('\n')
	}
	return b.Bytes()
}

type processorResponse struct {
	AuthCode string
	Network  string
}

var processorCache = map[string]*processorResponse{}

func simulateProcessorCrash(orderID string) (msg string, stack []byte) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() {
			if r := recover(); r != nil {
				msg = fmt.Sprint(r)
				stack = debug.Stack()
			}
		}()
		settleWithProcessor(orderID)
	}()
	<-done
	return msg, stack
}

//go:noinline
func settleWithProcessor(orderID string) string {
	resp := processorCache[orderID]
	return authorizeCard(resp)
}

//go:noinline
func authorizeCard(resp *processorResponse) string {
	return resp.Network + ":" + resp.AuthCode
}
