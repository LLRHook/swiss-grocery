package handlers

import (
	"database/sql"
	"encoding/json"
	"math"
	"net/http/httptest"
	"testing"

	"github.com/LLRHook/swiss-grocery/services/api/internal/models"
)

func TestPlanPurchase(t *testing.T) {
	sized := func(n float64) sql.NullFloat64 { return sql.NullFloat64{Float64: n, Valid: true} }
	none := sql.NullFloat64{}
	for _, tc := range []struct {
		quantity float64
		unit     string
		product  string
		size     sql.NullFloat64
		charged  float64 // zero means the units cannot be converted
		per      string
	}{
		// Grams
		{500, "g", "g", sized(500), 1, "500 g pack"},
		{501, "g", "g", sized(500), 2, "500 g pack"},
		{600, "g", "kg", sized(0.5), 2, "0.5 kg pack"},
		{1.2, "kg", "g", sized(500), 3, "500 g pack"},
		{500, "g", "kg", none, 0.5, "kg"}, // loose produce keeps its exact weight
		{0.5, "kg", "kg", none, 0.5, "kg"},
		// Millilitres
		{200, "ml", "liter", sized(1), 1, "1 liter pack"},
		{750, "ml", "l", sized(0.5), 2, "0.5 l pack"},
		{2, "dl", "ml", sized(250), 1, "250 ml pack"},
		{0.3, "l", "ml", sized(100), 3, "100 ml pack"},
		{1200, "ML ", "Liter", none, 2, "Liter"},
		// Pieces
		{3, "piece", "piece", none, 3, "piece"},
		{0.5, "piece", "piece", none, 1, "piece"},
		{6, "pcs", "piece", sized(6), 1, "6 piece pack"},
		{7, "Stk.", "piece", sized(6), 2, "6 piece pack"},
		// Packs are already what the listing sells
		{2, "pack", "g", sized(500), 2, "pack"},
		{0.5, "", "piece", none, 0.5, "item"},
		{2, "", "kg", none, 2, "kg"},
		{0, "g", "g", sized(500), 1, "500 g pack"},
		// No conversion
		{500, "g", "piece", none, 0, ""},
		{500, "g", "liter", sized(1), 0, ""},
		{200, "ml", "kg", sized(1), 0, ""},
		{3, "piece", "kg", none, 0, ""},
		{3, "piece", "pack", none, 0, ""},
		{1, "bag", "kg", none, 0, ""},
		{2, "tbsp", "g", sized(500), 0, ""},
		{200, "g", "g", none, 0, ""},
		{200, "g", "", none, 0, ""},
	} {
		got, ok := planPurchase(tc.quantity, tc.unit, tc.product, tc.size)
		if ok != (tc.charged != 0) {
			t.Errorf("%v %q of %q %v: converted=%v", tc.quantity, tc.unit, tc.product, tc.size, ok)
			continue
		}
		if ok && (float64(got.millis)/1000 != tc.charged || got.priceUnit != tc.per) {
			t.Errorf("%v %q of %q %v: got %+v, want %v per %q", tc.quantity, tc.unit, tc.product, tc.size, got, tc.charged, tc.per)
		}
	}
}

func TestPriceCentsRoundsOnceAndRejectsOverflow(t *testing.T) {
	for _, tc := range []struct{ cents, millis, want int64 }{
		{115, 500, 58}, {201, 500, 101}, {115, 1250, 144}, {0, 1000, 0}, {-115, 500, -58},
		{9999999999, 1000, 9999999999},
	} {
		if got, err := (purchase{millis: tc.millis}).priceCents(tc.cents); err != nil || got != tc.want {
			t.Errorf("%d x %d: got %d %v, want %d", tc.cents, tc.millis, got, err, tc.want)
		}
	}
	for _, millis := range []int64{9999999999, math.MaxInt64} {
		if _, err := (purchase{millis: millis}).priceCents(9999999999); err == nil {
			t.Errorf("%d did not overflow", millis)
		}
	}
}

// A meal plan copies recipe amounts onto the list. Both endpoints must charge
// packs, not one pack per gram, and say which line they could not convert.
func TestRecipeAmountsBecomePacks(t *testing.T) {
	cat := newSyntheticCatalog(0, 0)
	offer := func(store int, price float64) synthStoreProduct {
		return synthStoreProduct{storeID: store, currentPrice: price, currency: "CHF", inStock: true}
	}
	cat.productsByID[1] = synthProduct{id: 1, unit: "g", unitQuantity: floatPtr(500)}
	cat.productsByID[2] = synthProduct{id: 2, unit: "liter", unitQuantity: floatPtr(0.5)}
	cat.productsByID[3] = synthProduct{id: 3, unit: "piece", unitQuantity: floatPtr(6)}
	cat.productsByID[4] = synthProduct{id: 4, unit: "piece"}
	cat.pricesByProduct[1] = []synthStoreProduct{offer(1, 1.35), offer(2, 1.60)}
	cat.pricesByProduct[2] = []synthStoreProduct{offer(1, 0.95)}
	cat.pricesByProduct[3] = []synthStoreProduct{offer(1, 3.20)}
	cat.pricesByProduct[4] = []synthStoreProduct{offer(1, 2.00)}
	cat.listItems[1] = []synthListItem{
		{id: 1, productID: intPtr(1), name: "Flour", quantity: 600, unit: strPtr("g")},
		{id: 2, productID: intPtr(2), name: "Milk", quantity: 750, unit: strPtr("ml")},
		{id: 3, productID: intPtr(3), name: "Eggs", quantity: 7, unit: strPtr("piece")},
		{id: 4, productID: intPtr(4), name: "Cheese", quantity: 200, unit: strPtr("g")},
	}
	app, _, _, cleanup := newTestApp(cat, false)
	defer cleanup()

	r := readReceipt(t, app, "1", 200)
	if r.Priced != 3 || *r.Subtotal != 270+190+640 {
		t.Fatalf("receipt charged %d for %d lines", *r.Subtotal, r.Priced)
	}
	if flour := r.Lines[0]; flour.Charged != 2 || flour.PriceUnit != "500 g pack" || flour.Offers[1].LineCents != 320 || flour.UnitMismatch {
		t.Fatalf("flour %+v", flour)
	}
	if cheese := r.Lines[3]; !cheese.UnitMismatch || cheese.Offers == nil || len(cheese.Offers) != 0 || cheese.PriceUnit != "" {
		t.Fatalf("grams of a product sold by the piece must be reported, got %+v", cheese)
	}

	res, err := app.Test(httptest.NewRequest("GET", "/api/v1/lists/1/optimize", nil))
	if err != nil || res.StatusCode != 200 {
		t.Fatal("optimize failed", err)
	}
	defer res.Body.Close()
	var plan models.OptimizedPlan
	if err := json.NewDecoder(res.Body).Decode(&plan); err != nil {
		t.Fatal(err)
	}
	if plan.TotalCost != 11 || plan.Savings != 0.5 || plan.UnpricedLinkedItems != 1 || plan.UnitMismatchItems != 1 {
		t.Fatalf("optimizer disagrees with the receipt: %+v", plan)
	}
}
