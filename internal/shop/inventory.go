package shop

import (
	"net/http"
	"sync"

	"kachabazar/internal/httpx"
)

const (
	initialStock   = 200
	restockBelow   = 20
	restockAmount  = 150
	outOfStockHint = 0 // what we claim is left when a random stock-out is injected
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

	inv.mu.Lock()
	left, known := inv.stock[in.SKU]
	if !known {
		inv.mu.Unlock()
		inv.Log.WarnContext(ctx, "unknown sku", "order_id", in.OrderID, "sku", in.SKU, "qty", in.Qty)
		httpx.Error(w, http.StatusNotFound, "unknown_sku", "no such sku")
		return
	}
	// A random "stock-out" (ERROR_RATE) models a race with another warehouse.
	if inv.Fault.Fail() || left < in.Qty {
		inv.mu.Unlock()
		available := left
		if available >= in.Qty {
			available = outOfStockHint
		}
		inv.Log.WarnContext(ctx, "out of stock", "order_id", in.OrderID, "sku", in.SKU,
			"qty", in.Qty, "available", available)
		httpx.Error(w, http.StatusConflict, "out_of_stock", "not enough stock")
		return
	}
	left -= in.Qty
	restocked := false
	if left < restockBelow {
		left += restockAmount
		restocked = true
	}
	inv.stock[in.SKU] = left
	inv.mu.Unlock()

	inv.Log.InfoContext(ctx, "stock reserved", "order_id", in.OrderID, "sku", in.SKU,
		"qty", in.Qty, "remaining", left)
	if restocked {
		inv.Log.InfoContext(ctx, "restocked from warehouse", "sku", in.SKU, "added", restockAmount, "remaining", left)
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"order_id": in.OrderID, "sku": in.SKU, "reserved": in.Qty})
}

func (inv *inventory) getStock(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	sku := r.PathValue("sku")
	inv.mu.Lock()
	left, ok := inv.stock[sku]
	inv.mu.Unlock()
	inv.Log.DebugContext(ctx, "stock lookup", "sku", sku, "found", ok)
	if !ok {
		httpx.Error(w, http.StatusNotFound, "unknown_sku", "no such sku")
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"sku": sku, "available": left})
}
