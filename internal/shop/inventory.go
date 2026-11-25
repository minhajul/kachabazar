package shop

import (
	"net/http"
	"sync"

	"kachabazar/internal/httpx"
)

const (
	initialStock  = 200
	restockBelow  = 20
	restockAmount = 150
)

// inventory keeps per-pod, in-memory stock. It logs in PLAIN TEXT (see logx.Text).
type inventory struct {
	Deps
	mu    sync.Mutex
	stock map[string]int
}

func newInventory(d Deps) *inventory {
	inv := &inventory{Deps: d, stock: make(map[string]int, len(catalog))}
	for sku := range catalog {
		inv.stock[sku] = initialStock
	}
	return inv
}

func (inv *inventory) routes(mux *http.ServeMux) {
	mux.HandleFunc("POST /reserve", inv.reserve)
	mux.HandleFunc("POST /release", inv.release)
	mux.HandleFunc("GET /stock/{sku}", inv.getStock)
}

func (inv *inventory) reserve(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var in reserveRequest
	if err := httpx.DecodeJSON(w, r, &in); err != nil || in.SKU == "" || in.Qty < 1 {
		inv.Log.WarnContext(ctx, "bad reserve request", "sku", in.SKU, "qty", in.Qty)
		httpx.Error(w, http.StatusBadRequest, "bad_request", "sku and qty>0 required")
		return
	}
	inv.Fault.Sleep(ctx)

	res := inv.take(in.SKU, in.Qty)
	switch {
	case !res.known:
		inv.Log.WarnContext(ctx, "unknown sku", "order_id", in.OrderID, "sku", in.SKU, "qty", in.Qty)
		httpx.Error(w, http.StatusNotFound, errUnknownSKU, "no such sku")
		return
	case !res.ok:
		inv.Log.WarnContext(ctx, "out of stock", "order_id", in.OrderID, "sku", in.SKU,
			"qty", in.Qty, "available", res.available)
		httpx.Error(w, http.StatusConflict, errOutOfStock, "not enough stock")
		return
	}

	inv.Log.InfoContext(ctx, "stock reserved", "order_id", in.OrderID, "sku", in.SKU,
		"qty", in.Qty, "remaining", res.available)
	if res.restocked {
		inv.Log.InfoContext(ctx, "restocked from warehouse", "sku", in.SKU, "added", restockAmount, "remaining", res.available)
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"order_id": in.OrderID, "sku": in.SKU, "reserved": in.Qty})
}

type takeResult struct {
	known, ok, restocked bool
	available            int // stock after the reservation, or what we report on a stock-out
}

// take reserves qty of sku. A random stock-out (ERROR_RATE) models a race with
// another warehouse and reports 0 available.
func (inv *inventory) take(sku string, qty int) takeResult {
	inv.mu.Lock()
	defer inv.mu.Unlock()
	left, known := inv.stock[sku]
	switch {
	case !known:
		return takeResult{}
	case left < qty:
		return takeResult{known: true, available: left}
	case inv.Fault.Fail():
		return takeResult{known: true, available: 0}
	}
	left -= qty
	res := takeResult{known: true, ok: true}
	if left < restockBelow {
		left += restockAmount
		res.restocked = true
	}
	inv.stock[sku] = left
	res.available = left
	return res
}

// release puts a reservation back (orders calls it when payment fails).
func (inv *inventory) release(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var in reserveRequest
	if err := httpx.DecodeJSON(w, r, &in); err != nil || in.SKU == "" || in.Qty < 1 {
		inv.Log.WarnContext(ctx, "bad release request", "sku", in.SKU, "qty", in.Qty)
		httpx.Error(w, http.StatusBadRequest, "bad_request", "sku and qty>0 required")
		return
	}
	inv.mu.Lock()
	left, known := inv.stock[in.SKU]
	if known {
		left += in.Qty
		inv.stock[in.SKU] = left
	}
	inv.mu.Unlock()
	if !known {
		inv.Log.WarnContext(ctx, "unknown sku", "order_id", in.OrderID, "sku", in.SKU, "qty", in.Qty)
		httpx.Error(w, http.StatusNotFound, errUnknownSKU, "no such sku")
		return
	}
	inv.Log.InfoContext(ctx, "reservation released", "order_id", in.OrderID, "sku", in.SKU,
		"qty", in.Qty, "remaining", left)
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"order_id": in.OrderID, "sku": in.SKU, "released": in.Qty})
}

func (inv *inventory) getStock(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	sku := r.PathValue("sku")
	inv.mu.Lock()
	left, ok := inv.stock[sku]
	inv.mu.Unlock()
	inv.Log.DebugContext(ctx, "stock lookup", "sku", sku, "found", ok)
	if !ok {
		httpx.Error(w, http.StatusNotFound, errUnknownSKU, "no such sku")
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"sku": sku, "available": left})
}
