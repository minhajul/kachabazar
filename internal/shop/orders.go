package shop

import (
	"context"
	"log/slog"
	"net/http"
	"time"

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

const (
	errUnknownSKU = "unknown_sku"
	errOutOfStock = "out_of_stock"
)

const releaseTimeout = 5 * time.Second

type errorBody struct {
	Error string `json:"error"`
}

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

	reserveURL := o.Cfg.InventoryURL + "/reserve"
	reservation := reserveRequest{OrderID: orderID, SKU: in.SKU, Qty: in.Qty}
	var invErr errorBody
	status, err := postJSON(ctx, o.Client, reserveURL, reservation, &invErr)
	if err != nil {
		o.downstreamFailed(w, r, log, "inventory", reserveURL, err)
		return
	}
	switch {
	case status == http.StatusConflict && invErr.Error == errOutOfStock:
		log.WarnContext(ctx, "order rejected", "reason", "out_of_stock")
		httpx.Error(w, http.StatusConflict, errOutOfStock, "not enough stock for "+in.SKU)
		return
	case status == http.StatusNotFound && invErr.Error == errUnknownSKU:
		log.WarnContext(ctx, "order rejected", "reason", "unknown_sku")
		httpx.Error(w, http.StatusNotFound, errUnknownSKU, "no such product "+in.SKU)
		return
	case status >= 300:
		log.ErrorContext(ctx, "order failed", "reason", "inventory_error", "downstream_status", status,
			"downstream_error", invErr.Error)
		httpx.Error(w, http.StatusBadGateway, "order_failed", "inventory error")
		return
	}

	amount := roundMoney(catalog[in.SKU] * float64(in.Qty))
	chargeURL := o.Cfg.PaymentsURL + "/charge"
	var cr chargeResponse
	status, err = postJSONKeyed(ctx, o.Client, chargeURL, orderID,
		chargeRequest{OrderID: orderID, UserID: in.UserID, Amount: amount, Currency: currency}, &cr)
	if err != nil {
		o.downstreamFailed(w, r, log, "payments", chargeURL, err)
		o.releaseStock(ctx, log, reservation)
		o.refundPayment(ctx, log, refundRequest{OrderID: orderID, Amount: amount, Currency: currency})
		return
	}
	switch {
	case status == http.StatusPaymentRequired:
		log.WarnContext(ctx, "order rejected", "reason", "card_declined", "amount", amount, "currency", currency)
		o.releaseStock(ctx, log, reservation)
		httpx.Error(w, http.StatusPaymentRequired, "card_declined", "payment was declined")
		return
	case status >= 300:
		log.ErrorContext(ctx, "order failed", "reason", "payment_error", "downstream_status", status,
			"amount", amount, "currency", currency)
		o.releaseStock(ctx, log, reservation)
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

func (o *orders) releaseStock(ctx context.Context, log *slog.Logger, res reserveRequest) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), releaseTimeout)
	defer cancel()
	url := o.Cfg.InventoryURL + "/release"
	status, err := postJSON(ctx, o.Client, url, res, nil)
	switch {
	case err != nil:
		log.ErrorContext(ctx, "stock release failed", "target", "inventory", "url", url, "error", err.Error())
	case status >= 300:
		log.ErrorContext(ctx, "stock release failed", "target", "inventory", "downstream_status", status)
	default:
		log.InfoContext(ctx, "stock released", "reason", "payment_failed")
	}
}

func (o *orders) refundPayment(ctx context.Context, log *slog.Logger, req refundRequest) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), releaseTimeout)
	defer cancel()
	url := o.Cfg.PaymentsURL + "/refund"
	log.InfoContext(ctx, "payment refund requested", "target", "payments", "amount", req.Amount, "currency", req.Currency)
	var out refundResponse
	status, err := postJSONKeyed(ctx, o.Client, url, req.OrderID, req, &out)
	switch {
	case err != nil:
		log.ErrorContext(ctx, "refund failed", "target", "payments", "url", url, "error", err.Error())
	case status >= 300:
		log.ErrorContext(ctx, "refund failed", "target", "payments", "downstream_status", status)
	case out.Status == refundStatusRefunded:
		log.InfoContext(ctx, "payment refunded", "refund_id", out.RefundID, "amount", req.Amount, "currency", req.Currency)
	case out.Status == refundStatusNothing:
		log.InfoContext(ctx, "refund not needed")
	default:
		log.ErrorContext(ctx, "refund failed", "target", "payments", "error", "unexpected refund status "+out.Status)
	}
}

func (o *orders) downstreamFailed(w http.ResponseWriter, r *http.Request, log *slog.Logger, target, url string, err error) {
	ctx := r.Context()
	log.ErrorContext(ctx, "downstream call failed", "target", target, "url", url, "error", err.Error())
	log.ErrorContext(ctx, "order failed", "reason", target+"_unreachable")
	httpx.Error(w, http.StatusBadGateway, "order_failed", target+" unreachable")
}
