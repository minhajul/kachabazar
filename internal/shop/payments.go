package shop

import (
	"bytes"
	"fmt"
	"net/http"
	"runtime/debug"
	"time"

	"kachabazar/internal/fault"
	"kachabazar/internal/httpx"
	"kachabazar/internal/trace"
)

type payments struct{ Deps }

func newPayments(d Deps) *payments { return &payments{Deps: d} }

func (p *payments) routes(mux *http.ServeMux) {
	mux.HandleFunc("POST /charge", p.charge)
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
	brand := fault.Pick(p.Fault, cardBrands)
	last4 := fmt.Sprintf("%04d", p.Fault.IntN(10000))
	waited := p.Fault.Sleep(ctx)

	if p.Fault.Fail() {
		if p.Fault.Chance(0.5) {
			p.Log.WarnContext(ctx, "card declined", "order_id", in.OrderID, "amount", in.Amount,
				"currency", in.Currency, "card_brand", brand, "card_last4", last4,
				"decline_reason", fault.Pick(p.Fault, declineReasons))
			httpx.Error(w, http.StatusPaymentRequired, "card_declined", "card was declined")
			return
		}
		// Processor SDK blew up: dump a Go panic-style trace to stderr (one write,
		// many lines) and log a structured error to stdout.
		msg, stack := simulateProcessorCrash(in.OrderID)
		_, _ = p.Stderr.Write(formatPanic(msg, stack))
		p.Log.ErrorContext(ctx, "payment processor crashed", "order_id", in.OrderID,
			"amount", in.Amount, "currency", in.Currency, "card_brand", brand,
			"error", msg, "stack_trace", "stderr")
		httpx.Error(w, http.StatusBadGateway, "processor_error", "payment processor failure")
		return
	}

	paymentID := "pay-" + trace.NewID()[:12]
	p.Log.InfoContext(ctx, "payment captured", "order_id", in.OrderID, "payment_id", paymentID,
		"amount", in.Amount, "currency", in.Currency, "card_brand", brand, "card_last4", last4,
		"processor_ms", httpx.Millis(waited))
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"payment_id": paymentID, "status": "captured"})
}

// formatPanic renders what an unrecovered nil-pointer panic looks like in Go:
//
//	panic: runtime error: ... [recovered]
//	[signal SIGSEGV: ...]
//	<blank>
//	goroutine N [running]:
//	pkg.func(...)
//		/path/file.go:123 +0x1d
//
// That shape is exactly what Fluent Bit's built-in "go" multiline parser expects.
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

// processorResponse mimics a third-party payment SDK response.
type processorResponse struct {
	AuthCode string
	Network  string
}

// processorCache is always empty, so lookups return nil and authorizeCard
// dereferences a nil pointer — a genuine runtime panic with a genuine stack.
var processorCache = map[string]*processorResponse{}

// simulateProcessorCrash triggers and recovers a real panic in a separate
// goroutine and returns the panic message and the goroutine's stack.
//
// Only plain functions (no methods with pointer receivers) are on this stack:
// Fluent Bit's "go" multiline parser does not recognise frames like
// "pkg.(*T).Method(...)", which would split the trace into many events.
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
	return resp.Network + ":" + resp.AuthCode // resp is nil → SIGSEGV → runtime panic
}
