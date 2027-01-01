package handlers_test

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	_ "github.com/lib/pq"

	"github.com/LLRHook/swiss-grocery/services/api/internal/handlers"
	"github.com/LLRHook/swiss-grocery/services/api/internal/models"
	"github.com/LLRHook/swiss-grocery/services/api/internal/server"
)

// TestEnvPostgresDSN is the opt-in test-only environment variable for running
// real PostgreSQL integration tests in an isolated scratch schema.
// Left unset by default so normal `go test ./...` stays completely offline and safe.
const TestEnvPostgresDSN = "SWISS_GROCERY_TEST_PG_DSN"

var validSchemaNameRe = regexp.MustCompile(`^[a-z0-9_]+$`)

func addSearchPathToDSN(rawDSN, schema string) (string, error) {
	if !validSchemaNameRe.MatchString(schema) {
		return "", fmt.Errorf("invalid scratch schema name: %q", schema)
	}
	trimmed := strings.TrimSpace(rawDSN)
	if strings.HasPrefix(trimmed, "postgres://") || strings.HasPrefix(trimmed, "postgresql://") {
		u, err := url.Parse(trimmed)
		if err != nil {
			return "", fmt.Errorf("parse postgres URI: %w", err)
		}
		q := u.Query()
		q.Set("search_path", schema)
		u.RawQuery = q.Encode()
		return u.String(), nil
	}
	return fmt.Sprintf("%s search_path=%s", trimmed, schema), nil
}

func migrationsDir(t *testing.T) string {
	t.Helper()
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("unable to determine test file path")
	}
	// services/api/internal/handlers -> repo root -> db/migrations
	return filepath.Clean(filepath.Join(filepath.Dir(thisFile), "..", "..", "..", "..", "db", "migrations"))
}

func openIsolatedPostgresSchema(t *testing.T) (*sql.DB, string) {
	t.Helper()
	rawDSN := strings.TrimSpace(os.Getenv(TestEnvPostgresDSN))
	if rawDSN == "" {
		t.Skipf("skipping real PostgreSQL integration test: %s is not set", TestEnvPostgresDSN)
	}

	schema := fmt.Sprintf("sg_test_%d_%d", time.Now().UnixNano(), os.Getpid())
	if !validSchemaNameRe.MatchString(schema) {
		t.Fatalf("generated invalid schema identifier: %q", schema)
	}

	adminDB, err := sql.Open("postgres", rawDSN)
	if err != nil {
		t.Fatalf("open admin postgres connection: %v", err)
	}
	if err := adminDB.Ping(); err != nil {
		_ = adminDB.Close()
		t.Fatalf("ping postgres (%s): %v", TestEnvPostgresDSN, err)
	}

	if _, err := adminDB.Exec("CREATE SCHEMA " + schema); err != nil {
		_ = adminDB.Close()
		t.Fatalf("create scratch schema %s: %v", schema, err)
	}

	scopedDSN, err := addSearchPathToDSN(rawDSN, schema)
	if err != nil {
		_, _ = adminDB.Exec("DROP SCHEMA IF EXISTS " + schema + " CASCADE")
		_ = adminDB.Close()
		t.Fatalf("build scoped DSN: %v", err)
	}

	db, err := sql.Open("postgres", scopedDSN)
	if err != nil {
		_, _ = adminDB.Exec("DROP SCHEMA IF EXISTS " + schema + " CASCADE")
		_ = adminDB.Close()
		t.Fatalf("open schema-scoped postgres connection: %v", err)
	}
	db.SetMaxOpenConns(8)
	db.SetMaxIdleConns(4)

	t.Cleanup(func() {
		_ = db.Close()
		_, _ = adminDB.Exec("DROP SCHEMA IF EXISTS " + schema + " CASCADE")
		_ = adminDB.Close()
	})

	var activeSchema string
	if err := db.QueryRow("SELECT current_schema()").Scan(&activeSchema); err != nil {
		t.Fatalf("verify active schema: %v", err)
	}
	if activeSchema != schema {
		t.Fatalf("expected active schema %q, got %q", schema, activeSchema)
	}

	migDir := migrationsDir(t)
	for _, name := range []string{"001_initial.sql", "002_performance_indexes.sql", "003_optional_offer_time.sql"} {
		sqlBytes, err := os.ReadFile(filepath.Join(migDir, name))
		if err != nil {
			t.Fatalf("read migration %s: %v", name, err)
		}
		if _, err := db.Exec(string(sqlBytes)); err != nil {
			t.Fatalf("apply migration %s in schema %s: %v", name, schema, err)
		}
	}

	return db, schema
}

func TestPostgresIntegration_RealMigrationsAndEndToEndAPI(t *testing.T) {
	db, schema := openIsolatedPostgresSchema(t)

	// Verify real project migrations created the seeded Swiss stores and performance indexes.
	var storeCount int
	if err := db.QueryRow(`SELECT COUNT(*) FROM stores`).Scan(&storeCount); err != nil {
		t.Fatalf("count seeded stores: %v", err)
	}
	if storeCount != 5 {
		t.Fatalf("expected 5 seeded Swiss stores, got %d", storeCount)
	}

	for _, idxName := range []string{
		"idx_products_name_btree",
		"idx_store_products_product_price",
		"idx_store_products_available_chf",
		"idx_shopping_list_items_list_id",
		"idx_shopping_list_items_list_linked",
	} {
		var exists bool
		if err := db.QueryRow(
			`SELECT EXISTS(SELECT 1 FROM pg_indexes WHERE schemaname = $1 AND indexname = $2)`,
			schema, idxName,
		).Scan(&exists); err != nil {
			t.Fatalf("check index %s: %v", idxName, err)
		}
		if !exists {
			t.Fatalf("expected migration index %s to exist in schema %s", idxName, schema)
		}
	}

	// Look up seeded store IDs by slug.
	storeID := func(slug string) int {
		var id int
		if err := db.QueryRow(`SELECT id FROM stores WHERE slug = $1`, slug).Scan(&id); err != nil {
			t.Fatalf("lookup store %s: %v", slug, err)
		}
		return id
	}
	migrosID := storeID("migros")
	coopID := storeID("coop")
	aldiID := storeID("aldi")
	lidlID := storeID("lidl")
	dennerID := storeID("denner")

	// Seed synthetic products (including leading-zero EAN and NULL optional fields).
	insertProduct := func(name string, brand, ean, imageURL *string, unit string, qty *float64) int {
		var id int
		if err := db.QueryRow(
			`INSERT INTO products (name, brand, ean, unit, unit_quantity, image_url)
			 VALUES ($1, $2, $3, $4, $5, $6) RETURNING id`,
			name, brand, ean, unit, qty, imageURL,
		).Scan(&id); err != nil {
			t.Fatalf("insert product %q: %v", name, err)
		}
		return id
	}
	sPtr := func(s string) *string { return &s }
	fPtr := func(f float64) *float64 { return &f }

	prodA := insertProduct("Bio Vollmilch 1L", sPtr("Migros Bio"), sPtr("0076100000001"), sPtr("https://cdn.example.ch/a.jpg"), "liter", fPtr(1.0))
	prodB := insertProduct("Naturaplan Vollmilch 1L", nil, sPtr("7610000000002"), nil, "liter", fPtr(1.0))
	prodOOS := insertProduct("Alpen Ruchbrot", nil, sPtr("7610000000003"), nil, "piece", nil)
	prodEUR := insertProduct("Import Pasta 500g", sPtr("Barilla"), sPtr("7610000000004"), nil, "pack", fPtr(0.5))
	prodUnlisted := insertProduct("Roast Kaffee Bohnen", nil, sPtr("7610000000005"), nil, "pack", nil)

	// Add 105 extra catalog items to verify real PostgreSQL limit clamping (limit=500 -> 100) and sorting.
	for i := 1; i <= 105; i++ {
		name := fmt.Sprintf("Synthetic Vollmilch Item %03d", i)
		insertProduct(name, nil, nil, nil, "piece", nil)
	}

	insertOffer := func(pid, sid int, price string, currency string, inStock bool) int {
		var spID int
		if err := db.QueryRow(
			`INSERT INTO store_products (product_id, store_id, current_price, currency, in_stock)
			 VALUES ($1, $2, $3::NUMERIC(10,2), $4, $5) RETURNING id`,
			pid, sid, price, currency, inStock,
		).Scan(&spID); err != nil {
			t.Fatalf("insert offer pid=%d sid=%d: %v", pid, sid, err)
		}
		return spID
	}

	// Product A: tricky half-cent exact NUMERIC rounding cases:
	//   - Aldi 0.80 CHF out-of-stock -> ignored
	//   - Lidl 0.85 EUR in-stock     -> ignored (non-CHF)
	//   - Migros 1.15 CHF in-stock   -> cheapest eligible (1.15 * 0.5 = 0.575 -> 0.58)
	//   - Coop 2.01 CHF in-stock     -> most expensive eligible (2.01 * 0.5 = 1.005 -> 1.01)
	insertOffer(prodA, aldiID, "0.80", "CHF", false)
	insertOffer(prodA, lidlID, "0.85", "EUR", true)
	spMigrosA := insertOffer(prodA, migrosID, "1.15", "CHF", true)
	insertOffer(prodA, coopID, "2.01", "CHF", true)

	// Price history points for Product A.
	if _, err := db.Exec(
		`INSERT INTO price_history (store_product_id, price, recorded_at) VALUES
		 ($1, 1.25, now() - interval '10 days'),
		 ($1, 1.15, now() - interval '1 day')`,
		spMigrosA,
	); err != nil {
		t.Fatalf("insert price history: %v", err)
	}

	// Product B: distinct product with duplicate display name in basket.
	//   - Denner 1.45 CHF in-stock -> cheapest (1.45 * 3 = 4.35)
	//   - Coop   1.95 CHF in-stock -> most expensive (1.95 * 3 = 5.85)
	insertOffer(prodB, dennerID, "1.45", "CHF", true)
	insertOffer(prodB, coopID, "1.95", "CHF", true)

	// Unavailable / non-CHF / unlisted linked products.
	insertOffer(prodOOS, migrosID, "3.20", "CHF", false)
	insertOffer(prodEUR, lidlID, "1.99", "EUR", true)
	// prodUnlisted intentionally has 0 store_products rows.

	// Construct real Fiber app with handlers wired against the isolated Postgres schema.
	opts := server.DefaultOptions()
	opts.EnableLogger = false
	app := server.New(db, opts)

	// Also create dedicated handlers sharing the same DB so we can inspect cache stats for coalescing.
	apiApp := fiber.New()
	api := apiApp.Group("/api/v1")
	ph := handlers.NewProductHandler(db)
	lh := handlers.NewListHandler(db)
	api.Get("/products", ph.List)
	api.Get("/products/:id", ph.Get)
	api.Get("/products/barcode/:ean", ph.GetByBarcode)
	api.Get("/products/:id/prices", ph.ComparePrice)
	api.Get("/products/:id/history", ph.PriceHistory)
	api.Post("/lists", lh.Create)
	api.Get("/lists/:id", lh.Get)
	api.Post("/lists/:id/items", lh.AddItem)
	api.Delete("/lists/:id/items/:itemId", lh.RemoveItem)
	api.Get("/lists/:id/optimize", lh.Optimize)

	// 1. Health check via server.New
	resp, err := app.Test(httptest.NewRequest("GET", "/health", nil))
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("health check failed: %v %v", err, resp)
	}
	_ = resp.Body.Close()

	// 2. Concurrent coalescing + real PostgreSQL FTS search + limit clamping + NULL metadata resilience.
	const burst = 12
	var wg sync.WaitGroup
	wg.Add(burst)
	bodies := make([][]byte, burst)
	for i := 0; i < burst; i++ {
		go func(idx int) {
			defer wg.Done()
			r, err := apiApp.Test(httptest.NewRequest("GET", "/api/v1/products?q=++VOLLMILCH++&limit=500&offset=-5", nil))
			if err != nil || r.StatusCode != 200 {
				t.Errorf("burst %d failed: %v %v", idx, err, r)
				return
			}
			buf := new(bytes.Buffer)
			_, _ = buf.ReadFrom(r.Body)
			_ = r.Body.Close()
			bodies[idx] = buf.Bytes()
		}(i)
	}
	wg.Wait()

	var searchResp struct {
		Products []models.Product `json:"products"`
		Count    int              `json:"count"`
	}
	if err := json.Unmarshal(bodies[0], &searchResp); err != nil {
		t.Fatalf("decode search response: %v", err)
	}
	if searchResp.Count != 100 {
		t.Fatalf("expected limit clamped to 100 on real Postgres, got %d", searchResp.Count)
	}
	for i := 1; i < len(searchResp.Products); i++ {
		if searchResp.Products[i].Name < searchResp.Products[i-1].Name {
			t.Fatalf("Postgres search results not sorted ASC at %d: %q < %q",
				i, searchResp.Products[i].Name, searchResp.Products[i-1].Name)
		}
	}
	for i := 1; i < burst; i++ {
		if !bytes.Equal(bodies[0], bodies[i]) {
			t.Fatalf("concurrent search response %d differed from response 0", i)
		}
	}
	sStats, _, _ := ph.CacheStats()
	if sStats.Misses != 1 || sStats.Hits+sStats.Coalesced != burst-1 {
		t.Fatalf("expected 1 DB miss and %d hits/coalesced across burst, got %+v", burst-1, sStats)
	}

	// 3. Barcode lookup (leading-zero EAN + NULL-brand product + zero-offer product) & price comparison/history.
	resp, err = apiApp.Test(httptest.NewRequest("GET", "/api/v1/products/barcode/0076100000001", nil))
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("leading-zero barcode failed: %v %v", err, resp)
	}
	var bcResp struct {
		Product models.Product      `json:"product"`
		Prices  []models.StorePrice `json:"prices"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&bcResp)
	_ = resp.Body.Close()
	if bcResp.Product.ID != prodA || bcResp.Product.EAN != "0076100000001" || len(bcResp.Prices) != 4 {
		t.Fatalf("unexpected barcode response: %+v", bcResp)
	}
	for i := 1; i < len(bcResp.Prices); i++ {
		if bcResp.Prices[i].Price < bcResp.Prices[i-1].Price {
			t.Fatalf("barcode prices not sorted ASC: %+v", bcResp.Prices)
		}
	}

	// Zero-offer product barcode returns empty prices slice (not 404).
	resp, err = apiApp.Test(httptest.NewRequest("GET", "/api/v1/products/barcode/7610000000005", nil))
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("zero-offer barcode failed: %v %v", err, resp)
	}
	var emptyBC struct {
		Product models.Product      `json:"product"`
		Prices  []models.StorePrice `json:"prices"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&emptyBC)
	_ = resp.Body.Close()
	if emptyBC.Product.ID != prodUnlisted || len(emptyBC.Prices) != 0 {
		t.Fatalf("expected unlisted product with 0 prices, got %+v", emptyBC)
	}

	// Price comparison via leading-zero alias shares cache with canonical product ID.
	resp, _ = apiApp.Test(httptest.NewRequest("GET", fmt.Sprintf("/api/v1/products/0%d/prices", prodA), nil))
	_ = resp.Body.Close()
	resp, _ = apiApp.Test(httptest.NewRequest("GET", fmt.Sprintf("/api/v1/products/%d/prices", prodA), nil))
	_ = resp.Body.Close()
	_, _, pStats := ph.CacheStats()
	if pStats.Misses != 1 || pStats.Hits != 1 {
		t.Fatalf("expected canonical product price cache hit across alias, got %+v", pStats)
	}

	// Price history returns ascending timestamps.
	resp, err = apiApp.Test(httptest.NewRequest("GET", fmt.Sprintf("/api/v1/products/%d/history?days=30", prodA), nil))
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("price history failed: %v %v", err, resp)
	}
	var histResp struct {
		History []models.PricePoint `json:"history"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&histResp)
	_ = resp.Body.Close()
	if len(histResp.History) != 2 || histResp.History[1].RecordedAt.Before(histResp.History[0].RecordedAt) {
		t.Fatalf("unexpected price history: %+v", histResp.History)
	}

	// 4. List CRUD, exact PostgreSQL NUMERIC rounding, fractional/duplicate/unavailable/non-CHF/checked items & cache invalidation.
	createReq := httptest.NewRequest("POST", "/api/v1/lists", bytes.NewBufferString(`{"name":"PG Exact Basket"}`))
	createReq.Header.Set("Content-Type", "application/json")
	resp, err = apiApp.Test(createReq)
	if err != nil || resp.StatusCode != 201 {
		t.Fatalf("create list failed: %v %v", err, resp)
	}
	var createdList struct {
		ID int `json:"id"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&createdList)
	_ = resp.Body.Close()
	listID := createdList.ID

	addItem := func(pid *int, name string, qty float64, unit string) int {
		payload := map[string]any{"name": name, "quantity": qty, "unit": unit}
		if pid != nil {
			payload["product_id"] = *pid
		}
		raw, _ := json.Marshal(payload)
		req := httptest.NewRequest("POST", fmt.Sprintf("/api/v1/lists/%d/items", listID), bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		r, err := apiApp.Test(req)
		if err != nil || r.StatusCode != 201 {
			t.Fatalf("add item %q failed: %v %v", name, err, r)
		}
		var out struct {
			ID int `json:"id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&out)
		_ = r.Body.Close()
		return out.ID
	}

	// Fractional half-cent item (1.15 * 0.5 = 0.575 -> 0.58; worst 2.01 * 0.5 = 1.005 -> 1.01; savings 0.43)
	addItem(&prodA, "Bio Milch", 0.5, "liter")
	// Duplicate display name, distinct product (1.45 * 3 = 4.35; worst 1.95 * 3 = 5.85; savings 1.50)
	addItem(&prodB, "Bio Milch", 3, "liter")
	// Duplicate line item of prodA (1.15 * 2 = 2.30; worst 2.01 * 2 = 4.02; savings 1.72)
	dupItemID := addItem(&prodA, "Bio Milch", 2, "liter")
	// Unpriced linked items: out-of-stock only, EUR-only, and zero-offer product
	addItem(&prodOOS, "Sold Out Bread", 1, "piece")
	addItem(&prodEUR, "Euro Pasta", 2, "pack")
	addItem(&prodUnlisted, "Unlisted Coffee", 1, "pack")
	// Unlinked item (not counted in unpriced_linked_items) + NULL unit via SQL
	if _, err := db.Exec(
		`INSERT INTO shopping_list_items (list_id, product_id, name, quantity, unit, checked)
		 VALUES ($1, NULL, 'Farmers Market Apples', 1, NULL, false),
		        ($1, $2, 'Already Bought Milk', 2, 'liter', true)`,
		listID, prodA,
	); err != nil {
		t.Fatalf("insert extra list items: %v", err)
	}
	lh.ClearCache()

	// Verify GET /lists/0<id> preserves NULL unit item and returns all 8 items.
	resp, err = apiApp.Test(httptest.NewRequest("GET", fmt.Sprintf("/api/v1/lists/0%d", listID), nil))
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("get list via alias failed: %v %v", err, resp)
	}
	var fetchedList models.ShoppingList
	_ = json.NewDecoder(resp.Body).Decode(&fetchedList)
	_ = resp.Body.Close()
	if len(fetchedList.Items) != 8 {
		t.Fatalf("expected 8 list items (including NULL unit & checked), got %d", len(fetchedList.Items))
	}

	// Verify Optimize exact PostgreSQL NUMERIC arithmetic via leading-zero alias:
	//   Migros: 0.58 + 2.30 = 2.88 (2 items)
	//   Denner: 4.35 (1 item)
	//   TotalCost = 7.23, Savings = 0.43 + 1.50 + 1.72 = 3.65, UnpricedLinkedItems = 3
	resp, err = apiApp.Test(httptest.NewRequest("GET", fmt.Sprintf("/api/v1/lists/0%d/optimize", listID), nil))
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("optimize failed: %v %v", err, resp)
	}
	var plan models.OptimizedPlan
	_ = json.NewDecoder(resp.Body).Decode(&plan)
	_ = resp.Body.Close()

	if plan.TotalCost != 7.23 || plan.Savings != 3.65 || plan.Currency != "CHF" || plan.UnpricedLinkedItems != 3 {
		t.Fatalf("exact Postgres NUMERIC optimize mismatch: got %+v, want total=7.23 savings=3.65 currency=CHF unpriced=3", plan)
	}
	if len(plan.StorePlans) != 2 {
		t.Fatalf("expected 2 store plans (Migros, Denner), got %+v", plan.StorePlans)
	}
	if plan.StorePlans[0].Store.ID != migrosID || plan.StorePlans[0].Subtotal != 2.88 || len(plan.StorePlans[0].Items) != 2 {
		t.Fatalf("unexpected Migros plan: %+v", plan.StorePlans[0])
	}
	if plan.StorePlans[1].Store.ID != dennerID || plan.StorePlans[1].Subtotal != 4.35 || len(plan.StorePlans[1].Items) != 1 {
		t.Fatalf("unexpected Denner plan: %+v", plan.StorePlans[1])
	}

	// Canonical alias hit check: GET /lists/<id>/optimize hits the cache warmed by /lists/0<id>/optimize.
	resp, _ = apiApp.Test(httptest.NewRequest("GET", fmt.Sprintf("/api/v1/lists/%d/optimize", listID), nil))
	_ = resp.Body.Close()
	_, optStats := lh.CacheStats()
	if optStats.Hits < 1 {
		t.Fatalf("expected optimize cache hit across canonical alias, got %+v", optStats)
	}

	// DELETE duplicate item via canonical/alias path invalidates cache immediately:
	//   Remaining Migros: 0.58; Denner: 4.35 -> TotalCost = 4.93, Savings = 0.43 + 1.50 = 1.93, Unpriced = 3.
	delReq := httptest.NewRequest("DELETE", fmt.Sprintf("/api/v1/lists/%d/items/0%d", listID, dupItemID), nil)
	resp, err = apiApp.Test(delReq)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("delete item failed: %v %v", err, resp)
	}
	_ = resp.Body.Close()

	resp, err = apiApp.Test(httptest.NewRequest("GET", fmt.Sprintf("/api/v1/lists/0%d/optimize", listID), nil))
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("post-delete optimize failed: %v %v", err, resp)
	}
	var afterDel models.OptimizedPlan
	_ = json.NewDecoder(resp.Body).Decode(&afterDel)
	_ = resp.Body.Close()
	if afterDel.TotalCost != 4.93 || afterDel.Savings != 1.93 || afterDel.UnpricedLinkedItems != 3 {
		t.Fatalf("post-delete optimize mismatch: got %+v, want total=4.93 savings=1.93 unpriced=3", afterDel)
	}

	// Re-adding via POST /lists/<id>/items invalidates the cached alias immediately without ClearCache.
	addItem(&prodA, "Bio Milch", 2, "liter")
	resp, err = apiApp.Test(httptest.NewRequest("GET", fmt.Sprintf("/api/v1/lists/0%d/optimize", listID), nil))
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("post-readd optimize failed: %v %v", err, resp)
	}
	var afterReadd models.OptimizedPlan
	_ = json.NewDecoder(resp.Body).Decode(&afterReadd)
	_ = resp.Body.Close()
	if afterReadd.TotalCost != 7.23 || afterReadd.Savings != 3.65 || afterReadd.UnpricedLinkedItems != 3 {
		t.Fatalf("post-readd optimize mismatch (stale cache?): got %+v, want total=7.23 savings=3.65 unpriced=3", afterReadd)
	}
}
