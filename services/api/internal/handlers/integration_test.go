package handlers

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/LLRHook/swiss-grocery/services/api/internal/models"
)

func newTestApp(cat *synthCatalog, cacheEnabled bool) (*fiber.App, *ListHandler, *ProductHandler, func()) {
	db := openSynthDB(cat)
	app := fiber.New()
	api := app.Group("/api/v1")

	var lCfg ListCacheConfig
	var pCfg ProductCacheConfig
	if cacheEnabled {
		lCfg = DefaultListCacheConfig()
		pCfg = DefaultProductCacheConfig()
	}

	ph := NewProductHandlerWithCache(db, pCfg)
	api.Get("/products", ph.List)
	api.Get("/products/:id", ph.Get)
	api.Get("/products/barcode/:ean", ph.GetByBarcode)
	api.Get("/products/:id/prices", ph.ComparePrice)
	api.Get("/products/:id/history", ph.PriceHistory)

	lh := NewListHandlerWithCache(db, lCfg)
	api.Post("/lists", lh.Create)
	api.Get("/lists/:id", lh.Get)
	api.Post("/lists/:id/items", lh.AddItem)
	api.Delete("/lists/:id/items/:itemId", lh.RemoveItem)
	api.Get("/lists/:id/optimize", lh.Optimize)
	api.Get("/lists/:id/receipt", lh.Receipt)

	return app, lh, ph, func() { _ = db.Close() }
}

// oracleOptimize independently computes expected basket optimization directly from
// catalog state using the documented semantics: in-stock CHF offers only,
// unpriced linked item counting, per-line-item identity (sli.id), exact decimal
// rounding, exclusion of checked=true purchased items, and deterministic sorting.
func oracleOptimize(cat *synthCatalog, listID int) models.OptimizedPlan {
	cat.mu.RLock()
	defer cat.mu.RUnlock()

	type itemWin struct {
		itemID     int
		itemName   string
		store      models.Store
		lineCents  int64
		worstCents int64
	}

	items := append([]synthListItem(nil), cat.listItems[listID]...)
	sort.Slice(items, func(i, j int) bool { return items[i].id < items[j].id })

	wins := make([]itemWin, 0, len(items))
	unpriced := 0
	for _, it := range items {
		if it.productID == nil || it.checked {
			continue
		}
		var eligible []synthStoreProduct
		for _, sp := range cat.pricesByProduct[*it.productID] {
			if sp.inStock && sp.currency == "CHF" {
				eligible = append(eligible, sp)
			}
		}
		if len(eligible) == 0 {
			unpriced++
			continue
		}
		sort.Slice(eligible, func(i, j int) bool {
			if eligible[i].currentPrice != eligible[j].currentPrice {
				return eligible[i].currentPrice < eligible[j].currentPrice
			}
			return eligible[i].storeID < eligible[j].storeID
		})
		qty := it.quantity
		if qty <= 0 {
			qty = 1
		}
		bestSP := eligible[0]
		worstUnit := eligible[len(eligible)-1].currentPrice
		st := cat.stores[bestSP.storeID]
		wins = append(wins, itemWin{
			itemID:     it.id,
			itemName:   it.name,
			store:      models.Store{ID: st.id, Name: st.name, Slug: st.slug},
			lineCents:  roundNumericCents(bestSP.currentPrice, qty),
			worstCents: roundNumericCents(worstUnit, qty),
		})
	}

	sort.Slice(wins, func(i, j int) bool {
		if wins[i].store.ID != wins[j].store.ID {
			return wins[i].store.ID < wins[j].store.ID
		}
		if wins[i].itemName != wins[j].itemName {
			return wins[i].itemName < wins[j].itemName
		}
		return wins[i].itemID < wins[j].itemID
	})

	byStore := map[int]*models.StorePlan{}
	subtotals := map[int]int64{}
	var storeOrder []int
	var totalCents, worstTotalCents int64
	for _, w := range wins {
		sp, ok := byStore[w.store.ID]
		if !ok {
			sp = &models.StorePlan{Store: w.store, Items: []models.OptimizedItem{}}
			byStore[w.store.ID] = sp
			storeOrder = append(storeOrder, w.store.ID)
		}
		sp.Items = append(sp.Items, models.OptimizedItem{Name: w.itemName, Price: centsToCHF(w.lineCents)})
		subtotals[w.store.ID] += w.lineCents
		totalCents += w.lineCents
		worstTotalCents += w.worstCents
	}

	plans := make([]models.StorePlan, 0, len(storeOrder))
	for _, sid := range storeOrder {
		sp := byStore[sid]
		sp.Subtotal = centsToCHF(subtotals[sid])
		plans = append(plans, *sp)
	}

	return models.OptimizedPlan{
		TotalCost:           centsToCHF(totalCents),
		Currency:            "CHF",
		Savings:             centsToCHF(worstTotalCents - totalCents),
		UnpricedLinkedItems: unpriced,
		StorePlans:          plans,
	}
}

func TestOptimizePricingParityDeterminismAndBoundedRows(t *testing.T) {
	cat := newSyntheticCatalog(500, 50)
	app, _, _, cleanup := newTestApp(cat, false)
	defer cleanup()

	expected := oracleOptimize(cat, 1)
	if len(expected.StorePlans) < 2 {
		t.Fatalf("synthetic dataset should span multiple stores, got %d", len(expected.StorePlans))
	}

	var firstBody []byte
	for run := 0; run < 5; run++ {
		cat.metrics.reset()
		req := httptest.NewRequest("GET", "/api/v1/lists/1/optimize", nil)
		resp, err := app.Test(req)
		if err != nil {
			t.Fatalf("run %d: request failed: %v", run, err)
		}
		if resp.StatusCode != 200 {
			t.Fatalf("run %d: status=%d want 200", run, resp.StatusCode)
		}

		// Bounded workload checks: 1 SQL query, 50 rows returned (not 50*5=250).
		if q := cat.metrics.queriesExecuted.Load(); q != 1 {
			t.Fatalf("run %d: expected 1 query, got %d", run, q)
		}
		if r := cat.metrics.rowsReturned.Load(); r != 50 {
			t.Fatalf("run %d: expected 50 rows returned (5x reduction vs 250), got %d", run, r)
		}

		var got models.OptimizedPlan
		buf := new(bytes.Buffer)
		_, _ = buf.ReadFrom(resp.Body)
		_ = resp.Body.Close()
		if err := json.Unmarshal(buf.Bytes(), &got); err != nil {
			t.Fatalf("decode optimize: %v", err)
		}

		if run == 0 {
			firstBody = buf.Bytes()
		} else if !bytes.Equal(firstBody, buf.Bytes()) {
			t.Fatalf("non-deterministic Optimize JSON between run 0 and run %d", run)
		}

		if got.TotalCost != expected.TotalCost || got.Savings != expected.Savings || got.Currency != "CHF" {
			t.Fatalf("pricing mismatch: got total=%.2f savings=%.2f currency=%q, want total=%.2f savings=%.2f",
				got.TotalCost, got.Savings, got.Currency, expected.TotalCost, expected.Savings)
		}
		if len(got.StorePlans) != len(expected.StorePlans) {
			t.Fatalf("store plan count mismatch: got %d want %d", len(got.StorePlans), len(expected.StorePlans))
		}
		for i := range expected.StorePlans {
			gsp := got.StorePlans[i]
			esp := expected.StorePlans[i]
			if gsp.Store.ID != esp.Store.ID || gsp.Store.Slug != esp.Store.Slug || gsp.Subtotal != esp.Subtotal {
				t.Fatalf("store plan %d mismatch: got %+v want %+v", i, gsp, esp)
			}
			if len(gsp.Items) != len(esp.Items) {
				t.Fatalf("store %d item count mismatch: got %d want %d", gsp.Store.ID, len(gsp.Items), len(esp.Items))
			}
			for j := range esp.Items {
				if gsp.Items[j] != esp.Items[j] {
					t.Fatalf("store %d item %d mismatch: got %+v want %+v", gsp.Store.ID, j, gsp.Items[j], esp.Items[j])
				}
			}
		}
	}
}

func TestOptimizeEdgeCases(t *testing.T) {
	cat := newSyntheticCatalog(20, 0)
	now := time.Now().UTC()

	// List 2: empty list
	cat.lists[2] = synthList{id: 2, name: "Empty", createdAt: now}
	cat.listItems[2] = nil

	// List 3: unlinked item + tied-price item (qty=1) + distinct product sharing the exact
	// same display name ("Milk", qty=2) + single-store fractional qty item + purchased (checked=true) item.
	cat.pricesByProduct[1] = []synthStoreProduct{
		{id: 901, productID: 1, storeID: 4, currentPrice: 2.50, currency: "CHF", inStock: true, lastScrapedAt: now},
		{id: 902, productID: 1, storeID: 2, currentPrice: 2.50, currency: "CHF", inStock: true, lastScrapedAt: now},
		{id: 903, productID: 1, storeID: 1, currentPrice: 3.10, currency: "CHF", inStock: true, lastScrapedAt: now},
	}
	cat.pricesByProduct[2] = []synthStoreProduct{
		{id: 904, productID: 2, storeID: 3, currentPrice: 1.80, currency: "CHF", inStock: true, lastScrapedAt: now},
		{id: 905, productID: 2, storeID: 1, currentPrice: 2.30, currency: "CHF", inStock: true, lastScrapedAt: now},
	}
	cat.pricesByProduct[3] = []synthStoreProduct{
		{id: 906, productID: 3, storeID: 5, currentPrice: 4.00, currency: "CHF", inStock: true, lastScrapedAt: now},
	}
	cat.pricesByProduct[4] = []synthStoreProduct{
		{id: 907, productID: 4, storeID: 1, currentPrice: 9.90, currency: "CHF", inStock: true, lastScrapedAt: now},
		{id: 908, productID: 4, storeID: 2, currentPrice: 12.00, currency: "CHF", inStock: true, lastScrapedAt: now},
	}
	cat.lists[3] = synthList{id: 3, name: "Edge Cases", createdAt: now}
	cat.listItems[3] = []synthListItem{
		{id: 1, listID: 3, productID: nil, name: "Unlinked Homemade Item", quantity: 1, checked: false},
		{id: 2, listID: 3, productID: intPtr(1), name: "Milk", quantity: 1, checked: false},            // Store 2 (tie vs 4): 2.50, worst 3.10 -> savings 0.60
		{id: 3, listID: 3, productID: intPtr(2), name: "Milk", quantity: 2, checked: false},            // Distinct product with same name! Store 3: 1.80*2=3.60, worst 2.30*2=4.60 -> savings 1.00
		{id: 4, listID: 3, productID: intPtr(1), name: "Milk", quantity: 3, checked: false},            // Repeated line item same product! Store 2: 2.50*3=7.50, worst 3.10*3=9.30 -> savings 1.80
		{id: 5, listID: 3, productID: intPtr(3), name: "Cheese", quantity: 0.5, checked: false},        // Single-store fractional qty: Store 5: 4.00*0.5=2.00, savings 0.00
		{id: 6, listID: 3, productID: intPtr(4), name: "Already Bought", quantity: 2, checked: true},   // Purchased item must be excluded!
	}

	app, _, _, cleanup := newTestApp(cat, false)
	defer cleanup()

	// Empty list returns [] store_plans (not null) and 0 cost/savings.
	resp, err := app.Test(httptest.NewRequest("GET", "/api/v1/lists/2/optimize", nil))
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("empty optimize failed: err=%v status=%v", err, resp)
	}
	var emptyPlan models.OptimizedPlan
	_ = json.NewDecoder(resp.Body).Decode(&emptyPlan)
	_ = resp.Body.Close()
	if emptyPlan.TotalCost != 0 || emptyPlan.Savings != 0 || emptyPlan.StorePlans == nil || len(emptyPlan.StorePlans) != 0 {
		t.Fatalf("unexpected empty plan: %+v", emptyPlan)
	}

	// Edge-case list:
	// Store 2 (Coop): Milk (2.50) + Milk (7.50) = 10.00
	// Store 3 (Aldi): Milk (3.60) = 3.60
	// Store 5 (Denner): Cheese (2.00) = 2.00
	// TotalCost = 15.60; Savings = 0.60 + 1.00 + 1.80 + 0.00 = 3.40.
	// Purchased item #6 (Already Bought) must NOT appear or affect totals.
	resp, err = app.Test(httptest.NewRequest("GET", "/api/v1/lists/3/optimize", nil))
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("edge optimize failed: err=%v status=%v", err, resp)
	}
	var edgePlan models.OptimizedPlan
	_ = json.NewDecoder(resp.Body).Decode(&edgePlan)
	_ = resp.Body.Close()

	if edgePlan.TotalCost != 15.60 || edgePlan.Savings != 3.40 {
		t.Fatalf("edge pricing mismatch: got total=%.2f savings=%.2f, want total=15.60 savings=3.40",
			edgePlan.TotalCost, edgePlan.Savings)
	}
	if len(edgePlan.StorePlans) != 3 {
		t.Fatalf("expected 3 store plans [2, 3, 5], got %d: %+v", len(edgePlan.StorePlans), edgePlan.StorePlans)
	}
	if edgePlan.StorePlans[0].Store.ID != 2 || edgePlan.StorePlans[0].Subtotal != 10.00 || len(edgePlan.StorePlans[0].Items) != 2 {
		t.Fatalf("store 2 mismatch (repeated items dropped or miscounted): %+v", edgePlan.StorePlans[0])
	}
	if edgePlan.StorePlans[1].Store.ID != 3 || edgePlan.StorePlans[1].Subtotal != 3.60 || len(edgePlan.StorePlans[1].Items) != 1 {
		t.Fatalf("store 3 mismatch (distinct same-name product dropped): %+v", edgePlan.StorePlans[1])
	}
	if edgePlan.StorePlans[2].Store.ID != 5 || edgePlan.StorePlans[2].Subtotal != 2.00 || len(edgePlan.StorePlans[2].Items) != 1 {
		t.Fatalf("store 5 mismatch (fractional quantity wrong): %+v", edgePlan.StorePlans[2])
	}

	// Verify GET /lists/3 still returns the purchased item with checked=true.
	resp, err = app.Test(httptest.NewRequest("GET", "/api/v1/lists/3", nil))
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("get list 3 failed: %v %v", err, resp)
	}
	var list3 models.ShoppingList
	_ = json.NewDecoder(resp.Body).Decode(&list3)
	_ = resp.Body.Close()
	if len(list3.Items) != 6 || !list3.Items[5].Checked {
		t.Fatalf("expected 6 items with item 6 checked=true, got %+v", list3.Items)
	}
}

func TestListGetSingleQueryNullUnitAndLifecycleInvalidation(t *testing.T) {
	cat := newSyntheticCatalog(50, 2)
	// Set item #2 unit to NULL to ensure nullable unit is never silently dropped.
	cat.listItems[1][1].unit = nil

	app, lh, _, cleanup := newTestApp(cat, true)
	defer cleanup()

	// 1. Cold GET /lists/1 executes 1 SQL query (down from 2) and returns both items including NULL unit.
	cat.metrics.reset()
	resp, err := app.Test(httptest.NewRequest("GET", "/api/v1/lists/1", nil))
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("list get failed: %v %v", err, resp)
	}
	var list models.ShoppingList
	_ = json.NewDecoder(resp.Body).Decode(&list)
	_ = resp.Body.Close()
	if len(list.Items) != 2 {
		t.Fatalf("expected 2 items (including NULL unit), got %d", len(list.Items))
	}
	if q := cat.metrics.queriesExecuted.Load(); q != 1 {
		t.Fatalf("expected 1 SQL query via LEFT JOIN, got %d", q)
	}

	// 2. Warm GET /lists/1 hits cache with 0 SQL queries.
	cat.metrics.reset()
	resp, err = app.Test(httptest.NewRequest("GET", "/api/v1/lists/1", nil))
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("warm list get failed: %v %v", err, resp)
	}
	_ = resp.Body.Close()
	if q := cat.metrics.queriesExecuted.Load(); q != 0 {
		t.Fatalf("expected 0 SQL queries on warm cache hit, got %d", q)
	}

	// 3. Populate optimize cache, then verify AddItem invalidates both caches immediately.
	resp, _ = app.Test(httptest.NewRequest("GET", "/api/v1/lists/1/optimize", nil))
	var beforePlan models.OptimizedPlan
	_ = json.NewDecoder(resp.Body).Decode(&beforePlan)
	_ = resp.Body.Close()

	addBody := bytes.NewBufferString(`{"product_id": 10, "name": "Fresh Butter", "quantity": 1, "unit": "piece"}`)
	addReq := httptest.NewRequest("POST", "/api/v1/lists/1/items", addBody)
	addReq.Header.Set("Content-Type", "application/json")
	resp, err = app.Test(addReq)
	if err != nil || resp.StatusCode != 201 {
		t.Fatalf("add item failed: %v %v", err, resp)
	}
	var created struct {
		ID int `json:"id"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&created)
	_ = resp.Body.Close()

	// Next Optimize must reflect the newly added item immediately (higher total cost).
	resp, _ = app.Test(httptest.NewRequest("GET", "/api/v1/lists/1/optimize", nil))
	var afterAddPlan models.OptimizedPlan
	_ = json.NewDecoder(resp.Body).Decode(&afterAddPlan)
	_ = resp.Body.Close()
	if afterAddPlan.TotalCost <= beforePlan.TotalCost {
		t.Fatalf("expected optimize total to increase after AddItem: before=%.2f after=%.2f",
			beforePlan.TotalCost, afterAddPlan.TotalCost)
	}

	// 4. RemoveItem invalidates cache immediately and restores original total cost.
	delReq := httptest.NewRequest("DELETE", fmt.Sprintf("/api/v1/lists/1/items/%d", created.ID), nil)
	resp, err = app.Test(delReq)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("delete item failed: %v %v", err, resp)
	}
	_ = resp.Body.Close()

	resp, _ = app.Test(httptest.NewRequest("GET", "/api/v1/lists/1/optimize", nil))
	var afterDelPlan models.OptimizedPlan
	_ = json.NewDecoder(resp.Body).Decode(&afterDelPlan)
	_ = resp.Body.Close()
	if afterDelPlan.TotalCost != beforePlan.TotalCost {
		t.Fatalf("expected optimize total %.2f after RemoveItem, got %.2f",
			beforePlan.TotalCost, afterDelPlan.TotalCost)
	}

	// 5. Missing list returns 404 and is not cached.
	resp, _ = app.Test(httptest.NewRequest("GET", "/api/v1/lists/9999", nil))
	if resp.StatusCode != 404 {
		t.Fatalf("expected 404 for unknown list, got %d", resp.StatusCode)
	}
	_ = resp.Body.Close()

	lStats, oStats := lh.CacheStats()
	if lStats.Hits < 1 || oStats.Invalidations < 2 {
		t.Fatalf("unexpected cache stats: list=%+v opt=%+v", lStats, oStats)
	}
}

func TestProductSearchSortingClampingNullResilienceAndNormalization(t *testing.T) {
	cat := newSyntheticCatalog(500, 10)
	app, _, ph, cleanup := newTestApp(cat, true)
	defer cleanup()

	// 1. Limit clamping: ?limit=500 must be bounded to 100 (never dump full catalog).
	cat.metrics.reset()
	resp, err := app.Test(httptest.NewRequest("GET", "/api/v1/products?limit=500&offset=-10", nil))
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("clamped list failed: %v %v", err, resp)
	}
	var page struct {
		Products []models.Product `json:"products"`
		Count    int              `json:"count"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&page)
	_ = resp.Body.Close()
	if page.Count != 100 {
		t.Fatalf("expected limit clamped to 100, got %d", page.Count)
	}
	if r := cat.metrics.rowsReturned.Load(); r != 100 {
		t.Fatalf("expected bounded 100 rows returned, got %d", r)
	}

	// Verify deterministic ascending name order.
	for i := 1; i < len(page.Products); i++ {
		if page.Products[i].Name < page.Products[i-1].Name {
			t.Fatalf("products not sorted by name ASC at index %d: %q < %q",
				i, page.Products[i].Name, page.Products[i-1].Name)
		}
	}

	// 2. NULL brand/image_url products (ids 491..500) must NOT be silently dropped.
	// Fetch all 500 across 5 bounded pages of 100 and confirm exact total == 500 with no duplicates.
	seen := make(map[int]bool, 500)
	for offset := 0; offset < 500; offset += 100 {
		resp, err := app.Test(httptest.NewRequest("GET", fmt.Sprintf("/api/v1/products?limit=100&offset=%d", offset), nil))
		if err != nil || resp.StatusCode != 200 {
			t.Fatalf("page offset=%d failed: %v", offset, err)
		}
		var pg struct {
			Products []models.Product `json:"products"`
			Count    int              `json:"count"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&pg)
		_ = resp.Body.Close()
		for _, p := range pg.Products {
			if seen[p.ID] {
				t.Fatalf("duplicate product id %d across pagination", p.ID)
			}
			seen[p.ID] = true
		}
	}
	if len(seen) != 500 {
		t.Fatalf("expected all 500 products including NULL metadata rows, got %d", len(seen))
	}

	// 3. Query normalization shares cache entry across case/whitespace variants.
	cat.metrics.reset()
	resp1, _ := app.Test(httptest.NewRequest("GET", "/api/v1/products?q=Bio+Vollmilch&limit=20", nil))
	buf1 := new(bytes.Buffer)
	_, _ = buf1.ReadFrom(resp1.Body)
	_ = resp1.Body.Close()

	resp2, _ := app.Test(httptest.NewRequest("GET", "/api/v1/products?q=++bio+++VOLLMILCH++&limit=20", nil))
	buf2 := new(bytes.Buffer)
	_, _ = buf2.ReadFrom(resp2.Body)
	_ = resp2.Body.Close()

	if !bytes.Equal(buf1.Bytes(), buf2.Bytes()) {
		t.Fatalf("normalized query variants produced different payloads")
	}
	if q := cat.metrics.queriesExecuted.Load(); q != 1 {
		t.Fatalf("expected normalized search variant to hit cache (1 DB query total), got %d", q)
	}
	sStats, _, _ := ph.CacheStats()
	if sStats.Hits < 1 {
		t.Fatalf("expected search cache hit, got %+v", sStats)
	}
}

func TestBarcodeSingleQueryAndNoPriceProduct(t *testing.T) {
	cat := newSyntheticCatalog(20, 0)
	// Product 20 has 0 store prices to verify LEFT JOIN preserves product with empty prices array.
	cat.pricesByProduct[20] = nil

	app, _, _, cleanup := newTestApp(cat, true)
	defer cleanup()

	// 1. Product with 5 store prices -> 1 SQL query (down from 2), sorted by price ASC.
	cat.metrics.reset()
	resp, err := app.Test(httptest.NewRequest("GET", "/api/v1/products/barcode/7610000000001", nil))
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("barcode lookup failed: %v %v", err, resp)
	}
	var res struct {
		Product models.Product      `json:"product"`
		Prices  []models.StorePrice `json:"prices"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&res)
	_ = resp.Body.Close()

	if q := cat.metrics.queriesExecuted.Load(); q != 1 {
		t.Fatalf("expected 1 SQL query for barcode lookup, got %d", q)
	}
	if res.Product.ID != 1 || len(res.Prices) != 5 {
		t.Fatalf("unexpected barcode result: product=%+v prices=%d", res.Product, len(res.Prices))
	}
	for i := 1; i < len(res.Prices); i++ {
		if res.Prices[i].Price < res.Prices[i-1].Price {
			t.Fatalf("barcode prices not sorted ASC: %+v", res.Prices)
		}
	}

	// 2. Product with 0 store listings returns 200 with empty prices slice.
	resp, err = app.Test(httptest.NewRequest("GET", "/api/v1/products/barcode/7610000000020", nil))
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("zero-price barcode lookup failed: %v %v", err, resp)
	}
	var emptyRes struct {
		Product models.Product      `json:"product"`
		Prices  []models.StorePrice `json:"prices"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&emptyRes)
	_ = resp.Body.Close()
	if emptyRes.Product.ID != 20 || emptyRes.Prices == nil || len(emptyRes.Prices) != 0 {
		t.Fatalf("expected product 20 with empty prices, got %+v", emptyRes)
	}

	// 3. Unknown barcode returns 404.
	resp, _ = app.Test(httptest.NewRequest("GET", "/api/v1/products/barcode/0000000000000", nil))
	if resp.StatusCode != 404 {
		t.Fatalf("expected 404 for unknown barcode, got %d", resp.StatusCode)
	}
	_ = resp.Body.Close()
}

func TestProductSearchConcurrentBurstSingleflight(t *testing.T) {
	cat := newSyntheticCatalog(500, 10)
	cat.setQueryDelay(15 * time.Millisecond)
	app, _, ph, cleanup := newTestApp(cat, true)
	defer cleanup()

	cat.metrics.reset()
	const burst = 16
	var wg sync.WaitGroup
	wg.Add(burst)
	for i := 0; i < burst; i++ {
		go func() {
			defer wg.Done()
			resp, err := app.Test(httptest.NewRequest("GET", "/api/v1/products?q=Emmentaler&limit=20", nil))
			if err != nil || resp.StatusCode != 200 {
				t.Errorf("burst request failed: %v %v", err, resp)
				return
			}
			_ = resp.Body.Close()
		}()
	}
	wg.Wait()

	if q := cat.metrics.queriesExecuted.Load(); q != 1 {
		t.Fatalf("expected %d concurrent cold searches to coalesce into 1 DB query, got %d", burst, q)
	}
	sStats, _, _ := ph.CacheStats()
	if sStats.Coalesced < 1 {
		t.Fatalf("expected singleflight coalescing > 0, got %+v", sStats)
	}
}

func TestProductDetailComparePriceHistoryAndListCreate(t *testing.T) {
	cat := newSyntheticCatalog(25, 2)
	app, _, _, cleanup := newTestApp(cat, true)
	defer cleanup()

	// 1. Product Get handles NULL brand/image_url product (id 25) cleanly.
	resp, err := app.Test(httptest.NewRequest("GET", "/api/v1/products/25", nil))
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("product get 25 failed: %v %v", err, resp)
	}
	var prod models.Product
	_ = json.NewDecoder(resp.Body).Decode(&prod)
	_ = resp.Body.Close()
	if prod.ID != 25 || prod.Name == "" {
		t.Fatalf("unexpected product 25: %+v", prod)
	}

	// Missing product -> 404
	resp, _ = app.Test(httptest.NewRequest("GET", "/api/v1/products/9999", nil))
	if resp.StatusCode != 404 {
		t.Fatalf("expected 404 for missing product, got %d", resp.StatusCode)
	}
	_ = resp.Body.Close()

	// 2. ComparePrice sorted ascending by price and warm-cached.
	cat.metrics.reset()
	resp, err = app.Test(httptest.NewRequest("GET", "/api/v1/products/1/prices", nil))
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("compare price failed: %v %v", err, resp)
	}
	var priceResp struct {
		Prices []models.StorePrice `json:"prices"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&priceResp)
	_ = resp.Body.Close()
	if len(priceResp.Prices) != 5 {
		t.Fatalf("expected 5 store prices, got %d", len(priceResp.Prices))
	}
	for i := 1; i < len(priceResp.Prices); i++ {
		if priceResp.Prices[i].Price < priceResp.Prices[i-1].Price {
			t.Fatalf("prices not sorted ASC: %+v", priceResp.Prices)
		}
	}
	// Second request hits cache.
	resp, _ = app.Test(httptest.NewRequest("GET", "/api/v1/products/1/prices", nil))
	_ = resp.Body.Close()
	if q := cat.metrics.queriesExecuted.Load(); q != 1 {
		t.Fatalf("expected 1 DB query across cold+warm ComparePrice, got %d", q)
	}

	// 3. PriceHistory returns ascending history and safely clamps days.
	resp, err = app.Test(httptest.NewRequest("GET", "/api/v1/products/1/history?days=9999", nil))
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("price history failed: %v %v", err, resp)
	}
	var histResp struct {
		History []models.PricePoint `json:"history"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&histResp)
	_ = resp.Body.Close()
	if len(histResp.History) == 0 {
		t.Fatal("expected non-empty price history for product 1")
	}
	for i := 1; i < len(histResp.History); i++ {
		if histResp.History[i].RecordedAt.Before(histResp.History[i-1].RecordedAt) {
			t.Fatalf("price history not sorted ASC at index %d", i)
		}
	}

	// 4. List Create defaults empty name to "My List" and works end-to-end.
	createReq := httptest.NewRequest("POST", "/api/v1/lists", bytes.NewBufferString(`{}`))
	createReq.Header.Set("Content-Type", "application/json")
	resp, err = app.Test(createReq)
	if err != nil || resp.StatusCode != 201 {
		t.Fatalf("list create failed: %v %v", err, resp)
	}
	var created struct {
		ID   int    `json:"id"`
		Name string `json:"name"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&created)
	_ = resp.Body.Close()
	if created.ID == 0 || created.Name != "My List" {
		t.Fatalf("unexpected created list: %+v", created)
	}
}

func TestCanonicalIDAliasesCacheCoherenceAndValidation(t *testing.T) {
	cat := newSyntheticCatalog(25, 2)
	app, _, _, cleanup := newTestApp(cat, true)
	defer cleanup()

	// 1. Leading-zero alias "/lists/01/optimize" and canonical "/lists/1/optimize"
	// share the exact same cache slot (1 DB query across both).
	cat.metrics.reset()
	resp1, err := app.Test(httptest.NewRequest("GET", "/api/v1/lists/01/optimize", nil))
	if err != nil || resp1.StatusCode != 200 {
		t.Fatalf("alias optimize failed: %v %v", err, resp1)
	}
	var p1 models.OptimizedPlan
	_ = json.NewDecoder(resp1.Body).Decode(&p1)
	_ = resp1.Body.Close()

	resp2, err := app.Test(httptest.NewRequest("GET", "/api/v1/lists/1/optimize", nil))
	if err != nil || resp2.StatusCode != 200 {
		t.Fatalf("canonical optimize failed: %v %v", err, resp2)
	}
	_ = resp2.Body.Close()
	if q := cat.metrics.queriesExecuted.Load(); q != 1 {
		t.Fatalf("expected /lists/01 and /lists/1 to share cache (1 query), got %d", q)
	}

	// 2. Mutation on "/lists/1/items" MUST invalidate reads on alias "/lists/01/optimize".
	addReq := httptest.NewRequest("POST", "/api/v1/lists/1/items",
		bytes.NewBufferString(`{"product_id": 10, "name": "Butter", "quantity": 2, "unit": "piece"}`))
	addReq.Header.Set("Content-Type", "application/json")
	resp, err := app.Test(addReq)
	if err != nil || resp.StatusCode != 201 {
		t.Fatalf("add item failed: %v %v", err, resp)
	}
	var added struct {
		ID int `json:"id"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&added)
	_ = resp.Body.Close()

	respAliasAfterAdd, _ := app.Test(httptest.NewRequest("GET", "/api/v1/lists/01/optimize", nil))
	var pAfterAdd models.OptimizedPlan
	_ = json.NewDecoder(respAliasAfterAdd.Body).Decode(&pAfterAdd)
	_ = respAliasAfterAdd.Body.Close()
	if pAfterAdd.TotalCost <= p1.TotalCost {
		t.Fatalf("alias /lists/01/optimize returned stale total %.2f <= %.2f after /lists/1 mutation",
			pAfterAdd.TotalCost, p1.TotalCost)
	}

	// 3. Delete via leading-zero aliases MUST invalidate canonical "/lists/1/optimize".
	delReq := httptest.NewRequest("DELETE", fmt.Sprintf("/api/v1/lists/01/items/0%d", added.ID), nil)
	resp, err = app.Test(delReq)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("alias delete failed: %v %v", err, resp)
	}
	_ = resp.Body.Close()

	respCanonAfterDel, _ := app.Test(httptest.NewRequest("GET", "/api/v1/lists/1/optimize", nil))
	var pAfterDel models.OptimizedPlan
	_ = json.NewDecoder(respCanonAfterDel.Body).Decode(&pAfterDel)
	_ = respCanonAfterDel.Body.Close()
	if pAfterDel.TotalCost != p1.TotalCost {
		t.Fatalf("canonical /lists/1/optimize returned %.2f, want %.2f after alias delete",
			pAfterDel.TotalCost, p1.TotalCost)
	}

	// 4. Product price comparison aliases share the same cache slot.
	cat.metrics.reset()
	rA, _ := app.Test(httptest.NewRequest("GET", "/api/v1/products/01/prices", nil))
	_ = rA.Body.Close()
	rB, _ := app.Test(httptest.NewRequest("GET", "/api/v1/products/1/prices", nil))
	_ = rB.Body.Close()
	if q := cat.metrics.queriesExecuted.Load(); q != 1 {
		t.Fatalf("expected /products/01/prices and /products/1/prices to share cache (1 query), got %d", q)
	}

	// 5. Invalid / non-positive IDs fail fast with HTTP 400 and 0 DB queries.
	cat.metrics.reset()
	for _, bad := range []string{
		"/api/v1/lists/abc",
		"/api/v1/lists/0/optimize",
		"/api/v1/lists/-5/optimize",
		"/api/v1/products/abc",
		"/api/v1/products/0/prices",
		"/api/v1/products/-2/history",
	} {
		resp, err := app.Test(httptest.NewRequest("GET", bad, nil))
		if err != nil || resp.StatusCode != 400 {
			t.Fatalf("expected 400 for %s, got err=%v status=%v", bad, err, resp)
		}
		_ = resp.Body.Close()
	}
	if q := cat.metrics.queriesExecuted.Load(); q != 0 {
		t.Fatalf("expected 0 DB queries for invalid IDs, got %d", q)
	}
}

func TestOptimizePostMutationReaderDoesNotJoinStaleInFlight(t *testing.T) {
	cat := newSyntheticCatalog(25, 2)
	expectedInitial := oracleOptimize(cat, 1).TotalCost
	cat.setQueryDelay(60 * time.Millisecond)
	app, _, _, cleanup := newTestApp(cat, true)
	defer cleanup()

	// Start Reader 1 on slow Optimize query.
	r1Done := make(chan models.OptimizedPlan, 1)
	go func() {
		resp, err := app.Test(httptest.NewRequest("GET", "/api/v1/lists/1/optimize", nil))
		if err != nil {
			t.Errorf("reader 1 err: %v", err)
			return
		}
		var p models.OptimizedPlan
		_ = json.NewDecoder(resp.Body).Decode(&p)
		_ = resp.Body.Close()
		r1Done <- p
	}()

	// Wait until Reader 1 is in flight in the DB, then mutate list 1 with zero delay
	// so AddItem completes while Reader 1's query is still in flight.
	time.Sleep(15 * time.Millisecond)
	cat.setQueryDelay(0)

	addReq := httptest.NewRequest("POST", "/api/v1/lists/1/items",
		bytes.NewBufferString(`{"product_id": 10, "name": "New Item", "quantity": 2, "unit": "piece"}`))
	addReq.Header.Set("Content-Type", "application/json")
	resp, err := app.Test(addReq)
	if err != nil || resp.StatusCode != 201 {
		t.Fatalf("add item failed: %v %v", err, resp)
	}
	_ = resp.Body.Close()

	expectedUpdated := oracleOptimize(cat, 1).TotalCost
	if expectedUpdated <= expectedInitial {
		t.Fatalf("sanity: expected updated total %.2f > initial %.2f", expectedUpdated, expectedInitial)
	}

	// Reader 2 starts AFTER AddItem completes while Reader 1 is still finishing.
	// Reader 2 MUST start a fresh flight and see expectedUpdated immediately.
	resp2, err := app.Test(httptest.NewRequest("GET", "/api/v1/lists/1/optimize", nil))
	if err != nil || resp2.StatusCode != 200 {
		t.Fatalf("reader 2 err: %v %v", err, resp2)
	}
	var p2 models.OptimizedPlan
	_ = json.NewDecoder(resp2.Body).Decode(&p2)
	_ = resp2.Body.Close()
	if p2.TotalCost != expectedUpdated {
		t.Fatalf("post-mutation reader received stale total %.2f, want %.2f", p2.TotalCost, expectedUpdated)
	}

	// Wait for Reader 1's old flight to finish; it must NOT overwrite Reader 2's fresh cache entry.
	<-r1Done

	resp3, _ := app.Test(httptest.NewRequest("GET", "/api/v1/lists/1/optimize", nil))
	var p3 models.OptimizedPlan
	_ = json.NewDecoder(resp3.Body).Decode(&p3)
	_ = resp3.Body.Close()
	if resp3.StatusCode != 200 || p3.TotalCost != expectedUpdated {
		t.Fatalf("stale flight overwrote fresh cache: status=%d got %.2f, want %.2f", resp3.StatusCode, p3.TotalCost, expectedUpdated)
	}
}

func TestOptimizeStockCurrencyExactRoundingAndUnpricedCount(t *testing.T) {
	cat := newSyntheticCatalog(20, 0)
	now := time.Now().UTC()

	// Product 1 ("Bio Milch"):
	//   - Store 3 (Aldi): 0.80 CHF out of stock -> MUST be ignored
	//   - Store 4 (Lidl): 0.90 EUR in stock     -> MUST be ignored (non-CHF)
	//   - Store 1 (Migros): 1.15 CHF in stock   -> cheapest eligible; 1.15 * 0.5 = 0.575 -> 0.58 (exact decimal, NOT 0.57 float drift!)
	//   - Store 2 (Coop): 2.01 CHF in stock     -> worst eligible;    2.01 * 0.5 = 1.005 -> 1.01 (exact decimal, NOT 1.00 float drift!)
	cat.pricesByProduct[1] = []synthStoreProduct{
		{id: 1001, productID: 1, storeID: 3, currentPrice: 0.80, currency: "CHF", inStock: false, lastScrapedAt: now},
		{id: 1002, productID: 1, storeID: 4, currentPrice: 0.90, currency: "EUR", inStock: true, lastScrapedAt: now},
		{id: 1003, productID: 1, storeID: 1, currentPrice: 1.15, currency: "CHF", inStock: true, lastScrapedAt: now},
		{id: 1004, productID: 1, storeID: 2, currentPrice: 2.01, currency: "CHF", inStock: true, lastScrapedAt: now},
	}
	// Product 2: only out-of-stock CHF offer -> unpriced
	cat.pricesByProduct[2] = []synthStoreProduct{
		{id: 1005, productID: 2, storeID: 1, currentPrice: 3.00, currency: "CHF", inStock: false, lastScrapedAt: now},
	}
	// Product 3: only EUR in-stock offer -> unpriced
	cat.pricesByProduct[3] = []synthStoreProduct{
		{id: 1006, productID: 3, storeID: 4, currentPrice: 2.50, currency: "EUR", inStock: true, lastScrapedAt: now},
	}
	// Product 4: zero store offers -> unpriced
	cat.pricesByProduct[4] = nil

	cat.lists[5] = synthList{id: 5, name: "Exact CHF & Stock", createdAt: now}
	cat.listItems[5] = []synthListItem{
		{id: 1, listID: 5, productID: intPtr(1), name: "Bio Milch", quantity: 0.5, checked: false}, // priced: 0.58, worst: 1.01, savings: 0.43
		{id: 2, listID: 5, productID: intPtr(2), name: "Bio Milch", quantity: 1, checked: false},   // duplicate display name, distinct unpriced product!
		{id: 3, listID: 5, productID: intPtr(3), name: "Euro Pasta", quantity: 2, checked: false},  // non-CHF only -> unpriced
		{id: 4, listID: 5, productID: intPtr(4), name: "No Offer", quantity: 1, checked: false},    // no store rows -> unpriced
		{id: 5, listID: 5, productID: intPtr(2), name: "Bought OOS", quantity: 1, checked: true},   // checked=true -> NOT counted unpriced
		{id: 6, listID: 5, productID: nil, name: "Free Text", quantity: 1, checked: false},         // unlinked -> NOT counted unpriced
	}

	app, _, _, cleanup := newTestApp(cat, false)
	defer cleanup()

	resp, err := app.Test(httptest.NewRequest("GET", "/api/v1/lists/5/optimize", nil))
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("optimize failed: %v %v", err, resp)
	}
	var got models.OptimizedPlan
	_ = json.NewDecoder(resp.Body).Decode(&got)
	_ = resp.Body.Close()

	if got.TotalCost != 0.58 || got.Savings != 0.43 || got.Currency != "CHF" {
		t.Fatalf("exact decimal CHF mismatch: got total=%.2f savings=%.2f currency=%q, want total=0.58 savings=0.43 currency=CHF",
			got.TotalCost, got.Savings, got.Currency)
	}
	if got.UnpricedLinkedItems != 3 {
		t.Fatalf("expected unpriced_linked_items=3 (out-of-stock, EUR-only, no-offer), got %d", got.UnpricedLinkedItems)
	}
	if len(got.StorePlans) != 1 || got.StorePlans[0].Store.ID != 1 || got.StorePlans[0].Subtotal != 0.58 {
		t.Fatalf("expected Migros (store 1) subtotal 0.58, got %+v", got.StorePlans)
	}
}
