package shop

import (
	"errors"
	"log/slog"
	"net/http"

	"kachabazar/internal/httpx"
	"kachabazar/internal/trace"
)

type orders struct{ Deps }

func newOrders(d Deps) *orders { return &orders{Deps: d} }

func (o *orders) routes(mux *http.ServeMux) {
	mux.HandleFunc("POST /orders", o.create)
}

type orderRequest struct {
	UserID int    `json:"user_id"`
	SKU    string `json:"sku"`
	Qty    int    `json:"qty"`
}

type reserveRequest struct {
	OrderID string `json:"order_id"`
	SKU     string `json:"sku"`
	Qty     int    `json:"qty"`
}

type chargeRequest struct {
	OrderID  string  `json:"order_id"`
	UserID   int     `json:"user_id"`
	Amount   float64 `json:"amount"`
	Currency string  `json:"currency"`
}

type chargeResponse struct {
	PaymentID string `json:"payment_id"`
	Error     string `json:"error"`
}

// create: validate → inventory /reserve → payments /charge.
func (o *orders) create(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var in orderRequest
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		o.Log.WarnContext(ctx, "invalid order payload", "error", err.Error())
		httpx.Error(w, http.StatusBadRequest, "invalid_json", "request body must be JSON")
		return
	}
	if in.SKU == "" || in.Qty < 1 || in.Qty > 20 {
		o.Log.WarnContext(ctx, "order rejected", "reason", "validation_failed",
			"sku", in.SKU, "qty", in.Qty, "user_id", in.UserID)
		httpx.Error(w, http.StatusBadRequest, "validation_failed", "sku required and qty must be 1..20")
		return
	}

	orderID := "ord-" + trace.NewID()[:10]
	log := o.Log.With("order_id", orderID, "sku", in.SKU, "qty", in.Qty)
	log.InfoContext(ctx, "order received", "user_id", in.UserID)
	o.Fault.Sleep(ctx)

	if o.Fault.Fail() {
		log.ErrorContext(ctx, "order failed", "reason", "db_write_timeout", "db", "orders-pg", "timeout_ms", 1500)
		httpx.Error(w, http.StatusInternalServerError, "order_failed", "could not persist order")
		return
	}

	// 1) Reserve stock.
	reserveURL := o.Cfg.InventoryURL + "/reserve"
	status, err := postJSON(ctx, o.Client, "inventory", reserveURL,
		reserveRequest{OrderID: orderID, SKU: in.SKU, Qty: in.Qty}, nil)
	if err != nil {
		o.downstreamFailed(w, r, log, "inventory", reserveURL, err)
		return
	}
	switch {
	case status == http.StatusConflict:
		log.WarnContext(ctx, "order rejected", "reason", "out_of_stock")
		httpx.Error(w, http.StatusConflict, "out_of_stock", "not enough stock for "+in.SKU)
		return
	case status == http.StatusNotFound:
		log.WarnContext(ctx, "order rejected", "reason", "unknown_sku")
		httpx.Error(w, http.StatusNotFound, "unknown_sku", "no such product "+in.SKU)
		return
	case status >= 300:
		log.ErrorContext(ctx, "order failed", "reason", "inventory_error", "downstream_status", status)
		httpx.Error(w, http.StatusBadGateway, "order_failed", "inventory error")
		return
	}

	// 2) Charge. Unknown SKUs were rejected by inventory, so the price exists.
	amount := roundMoney(catalog[in.SKU] * float64(in.Qty))
	chargeURL := o.Cfg.PaymentsURL + "/charge"
	var cr chargeResponse
	status, err = postJSON(ctx, o.Client, "payments", chargeURL,
		chargeRequest{OrderID: orderID, UserID: in.UserID, Amount: amount, Currency: currency}, &cr)
	if err != nil {
		o.downstreamFailed(w, r, log, "payments", chargeURL, err)
		return
	}
	switch {
	case status == http.StatusPaymentRequired:
		log.WarnContext(ctx, "order rejected", "reason", "card_declined", "amount", amount, "currency", currency)
		httpx.Error(w, http.StatusPaymentRequired, "card_declined", "payment was declined")
		return
	case status >= 300:
		log.ErrorContext(ctx, "order failed", "reason", "payment_error", "downstream_status", status,
			"amount", amount, "currency", currency)
		httpx.Error(w, http.StatusBadGateway, "order_failed", "payment error")
		return
	}

	log.InfoContext(ctx, "order confirmed", "amount", amount, "currency", currency,
		"payment_id", cr.PaymentID, "user_id", in.UserID)
	httpx.WriteJSON(w, http.StatusCreated, map[string]any{
		"order_id": orderID, "status": "confirmed", "amount": amount, "currency": currency,
		"payment_id": cr.PaymentID,
	})
}

// downstreamFailed handles a network-level failure (no HTTP response at all).
func (o *orders) downstreamFailed(w http.ResponseWriter, r *http.Request, log *slog.Logger, target, url string, err error) {
	ctx := r.Context()
	var ne *errNetwork
	if errors.As(err, &ne) {
		err = ne.err
	}
	log.ErrorContext(ctx, "downstream call failed", "target", target, "url", url, "error", err.Error())
	log.ErrorContext(ctx, "order failed", "reason", target+"_unreachable")
	httpx.Error(w, http.StatusBadGateway, "order_failed", target+" unreachable")
}
