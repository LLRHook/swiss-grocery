package handlers

import (
	"database/sql/driver"
	"encoding/json"
	"net/http/httptest"
	"os"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
)

func (c *synthConn) receiptRows(id int) (driver.Rows, error) {
	cols := []string{"list", "id", "product", "name", "quantity", "unit", "product_unit", "pack_size", "offers"}
	list, ok := c.cat.lists[id]
	if !ok {
		return c.wrapRows(cols, nil), nil
	}
	var rows [][]driver.Value
	for _, it := range c.cat.listItems[id] {
		if it.checked {
			continue
		}
		qty := it.quantity
		if qty <= 0 {
			qty = 1
		}
		offers := []receiptOffer{}
		var product synthProduct
		if it.productID != nil {
			product = c.cat.productsByID[*it.productID]
		}
		if it.productID != nil {
			for _, p := range c.cat.pricesByProduct[*it.productID] {
				if !p.inStock || p.currency != "CHF" {
					continue
				}
				offer := receiptOffer{StoreID: p.storeID, Store: c.cat.stores[p.storeID].name,
					UnitCents: roundNumericCents(p.currentPrice, 1)}
				if !p.lastScrapedAt.IsZero() {
					offer.LastScrapedAt = &p.lastScrapedAt
				}
				offers = append(offers, offer)
			}
		}
		sort.Slice(offers, func(i, j int) bool {
			if offers[i].UnitCents != offers[j].UnitCents {
				return offers[i].UnitCents < offers[j].UnitCents
			}
			return offers[i].StoreID < offers[j].StoreID
		})
		raw, err := json.Marshal(offers)
		if err != nil {
			return nil, err
		}
		rows = append(rows, []driver.Value{list.name, int64(it.id), nullableInt(it.productID), it.name, qty, nullableStr(it.unit, true), product.unit, nullableFloat(product.unitQuantity), raw})
	}
	if len(rows) == 0 {
		rows = append(rows, []driver.Value{list.name, nil, nil, "", float64(1), "", "", nil, []byte("[]")})
	}
	return c.wrapRows(cols, rows), nil
}

func demoBasket() *synthCatalog {
	cat := newSyntheticCatalog(0, 0)
	cat.lists[1] = synthList{id: 1, name: "Saturday market"}
	cat.stores[101] = synthStore{id: 101, name: "Birch"}
	cat.stores[102] = synthStore{id: 102, name: "Cedar"}
	cat.stores[103] = synthStore{id: 103, name: "Pine"}
	cat.productsByID[1] = synthProduct{id: 1, unit: "kg"} // loose, priced per kilogram
	cat.productsByID[2] = synthProduct{id: 2, unit: "piece"}
	cat.productsByID[3] = synthProduct{id: 3, unit: "piece"}
	stamp := time.Date(2025, 4, 12, 8, 30, 0, 0, time.UTC)
	cat.pricesByProduct[1] = []synthStoreProduct{
		{storeID: 102, currentPrice: 2.01, currency: "CHF", inStock: true},
		{storeID: 101, currentPrice: 1.15, currency: "CHF", inStock: true, lastScrapedAt: stamp},
		{storeID: 103, currentPrice: 0.10, currency: "EUR", inStock: true},
	}
	cat.pricesByProduct[2] = []synthStoreProduct{
		{storeID: 101, currentPrice: 2.7, currency: "CHF", inStock: true, lastScrapedAt: stamp},
		{storeID: 102, currentPrice: 2.4, currency: "CHF", inStock: true},
		{storeID: 103, currentPrice: 2.5, currency: "CHF", inStock: true, lastScrapedAt: stamp},
	}
	cat.pricesByProduct[3] = []synthStoreProduct{{storeID: 101, currentPrice: 1, currency: "CHF", inStock: false}}
	cat.listItems[1] = []synthListItem{
		{id: 1, productID: intPtr(1), name: "Pears", quantity: 0.5, unit: strPtr("kg")},
		{id: 2, productID: intPtr(2), name: "Oats", quantity: 2, unit: strPtr("pack")},
		{id: 3, productID: intPtr(1), name: "Pears", quantity: 1.25, unit: strPtr("kg")},
		{id: 4, productID: intPtr(3), name: "Flour", quantity: 1, unit: strPtr("bag")},
		{id: 5, name: "Flowers", quantity: 1},
		{id: 6, productID: intPtr(1), name: "Bought", quantity: 1, checked: true},
	}
	return cat
}

func readReceipt(t *testing.T, app *fiber.App, id string, status int) basketReceipt {
	t.Helper()
	res, err := app.Test(httptest.NewRequest("GET", "/api/v1/lists/"+id+"/receipt", nil))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != status {
		t.Fatalf("status %d want %d", res.StatusCode, status)
	}
	var r basketReceipt
	if status == 200 {
		if err := json.NewDecoder(res.Body).Decode(&r); err != nil {
			t.Fatal(err)
		}
	}
	return r
}

// Runnable offline probe. The mobile example must match the real handler byte
// for byte after JSON normalization, including explicit unknown timestamps.
func TestBasketReceipt(t *testing.T) {
	cat := demoBasket()
	app, lh, _, cleanup := newTestApp(cat, true)
	defer cleanup()
	readReceipt(t, app, "0", 400)
	readReceipt(t, app, "2147483648", 400)
	if cat.metrics.queriesExecuted.Load() != 0 {
		t.Fatal("invalid ID hit DB")
	}
	r := readReceipt(t, app, "01", 200)
	warm := readReceipt(t, app, "1", 200)
	if !reflect.DeepEqual(r, warm) || cat.metrics.queriesExecuted.Load() != 1 || cat.metrics.rowsReturned.Load() != 5 {
		t.Fatal("expected one query with one row per unchecked item and a warm alias hit")
	}
	raw, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("Cold 1 query / 5 rows, warm 0 queries. Fictional receipt %s", raw)
	demo, err := os.ReadFile("../../../../apps/mobile/demo.json")
	if err != nil {
		t.Fatal(err)
	}
	var got, want any
	if json.Unmarshal(raw, &got) != nil || json.Unmarshal(demo, &want) != nil || !reflect.DeepEqual(got, want) {
		t.Fatal("mobile demo differs from API response")
	}
	if r.Priced != 3 || *r.Subtotal != 682 || len(r.Stores) != 3 || *r.Stores[0].Extra != 60 || *r.Stores[1].Extra != 150 || r.Stores[2].Extra != nil {
		t.Fatalf("invalid coverage or comparison %+v", r)
	}
	if r.Lines[0].Offers[0].LineCents != 58 || r.Lines[0].Offers[1].LineCents != 101 || r.Lines[0].Offers[1].LastScrapedAt != nil {
		t.Fatal("lost half-cent rounding or supplied a missing timestamp")
	}
	readReceipt(t, app, "999", 404)
	remove, err := app.Test(httptest.NewRequest("DELETE", "/api/v1/lists/1/items/1", nil))
	if err != nil || remove.StatusCode != 200 {
		t.Fatal("remove failed", err)
	}
	remove.Body.Close()
	if after := readReceipt(t, app, "01", 200); len(after.Lines) != 4 || *after.Subtotal != 624 {
		t.Fatal("stale after remove")
	}
	add := httptest.NewRequest("POST", "/api/v1/lists/01/items", strings.NewReader(`{"name":"Salt"}`))
	add.Header.Set("Content-Type", "application/json")
	res, err := app.Test(add)
	if err != nil || res.StatusCode != 201 {
		t.Fatal("add failed", err)
	}
	res.Body.Close()
	if after := readReceipt(t, app, "1", 200); len(after.Lines) != 5 || after.Lines[4].Name != "Salt" {
		t.Fatal("stale after add")
	}
	lh.ClearCache()
	if lh.receiptCache.Len() != 0 {
		t.Fatal("receipt retained after clear")
	}
}

func TestReceiptEmptyMissingAndFree(t *testing.T) {
	cat := newSyntheticCatalog(0, 0)
	app, _, _, cleanup := newTestApp(cat, false)
	defer cleanup()
	if r := readReceipt(t, app, "1", 200); r.Lines == nil || len(r.Lines) != 0 || r.Subtotal != nil {
		t.Fatalf("empty %+v", r)
	}
	cat.listItems[1] = []synthListItem{{id: 1, productID: intPtr(1), name: "Unknown", quantity: 1}}
	if r := readReceipt(t, app, "1", 200); r.Priced != 0 || r.Subtotal != nil || len(r.Stores) != 0 {
		t.Fatalf("missing %+v", r)
	}
	cat.pricesByProduct[1] = []synthStoreProduct{{storeID: 2, currency: "CHF", inStock: true}, {storeID: 1, currency: "CHF", inStock: true}}
	if r := readReceipt(t, app, "1", 200); r.Priced != 1 || *r.Subtotal != 0 || r.Lines[0].Offers[0].StoreID != 1 {
		t.Fatalf("free %+v", r)
	}
}
