package handlers

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"math"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
)

type synthStore struct {
	id         int
	name       string
	slug       string
	websiteURL *string
}

type synthProduct struct {
	id           int
	name         string
	brand        *string
	categoryID   *int
	ean          *string
	unit         string
	unitQuantity *float64
	imageURL     *string
	tokens       map[string]struct{}
}

type synthStoreProduct struct {
	id            int
	productID     int
	storeID       int
	currentPrice  float64
	currency      string
	inStock       bool
	productURL    *string
	lastScrapedAt time.Time
}

type synthPriceHistory struct {
	storeProductID int
	price          float64
	recordedAt     time.Time
}

type synthList struct {
	id        int
	name      string
	createdAt time.Time
}

type synthListItem struct {
	id        int
	listID    int
	productID *int
	name      string
	quantity  float64
	unit      *string
	checked   bool
}

type synthMetrics struct {
	queriesExecuted atomic.Int64
	rowsReturned    atomic.Int64
	rowsEvaluated   atomic.Int64
}

func (m *synthMetrics) reset() {
	m.queriesExecuted.Store(0)
	m.rowsReturned.Store(0)
	m.rowsEvaluated.Store(0)
}

type synthCatalog struct {
	mu              sync.RWMutex
	stores          map[int]synthStore
	products        []synthProduct
	productsByID    map[int]synthProduct
	productsByEAN   map[string]synthProduct
	storeProducts   []synthStoreProduct
	pricesByProduct map[int][]synthStoreProduct
	priceHistory    []synthPriceHistory
	lists           map[int]synthList
	listItems       map[int][]synthListItem
	nextListID      int
	nextItemID      int
	metrics         synthMetrics
	queryDelayNs    atomic.Int64
}

func (cat *synthCatalog) setQueryDelay(d time.Duration) {
	cat.queryDelayNs.Store(int64(d))
}

func (cat *synthCatalog) getQueryDelay() time.Duration {
	return time.Duration(cat.queryDelayNs.Load())
}

func strPtr(s string) *string    { return &s }
func intPtr(i int) *int          { return &i }
func floatPtr(f float64) *float64 { return &f }

func simpleTokens(s string) map[string]struct{} {
	toks := make(map[string]struct{})
	var cur []rune
	flush := func() {
		if len(cur) > 0 {
			toks[string(cur)] = struct{}{}
			cur = cur[:0]
		}
	}
	for _, r := range strings.ToLower(s) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			cur = append(cur, r)
		} else {
			flush()
		}
	}
	flush()
	return toks
}

func matchesPlainToTSQuery(docTokens map[string]struct{}, q string) bool {
	qToks := simpleTokens(q)
	if len(qToks) == 0 {
		return false
	}
	for tok := range qToks {
		if _, ok := docTokens[tok]; !ok {
			return false
		}
	}
	return true
}

func newSyntheticCatalog(numProducts, basketItems int) *synthCatalog {
	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)

	stores := map[int]synthStore{
		1: {id: 1, name: "Migros", slug: "migros", websiteURL: strPtr("https://www.migros.ch")},
		2: {id: 2, name: "Coop", slug: "coop", websiteURL: strPtr("https://www.coop.ch")},
		3: {id: 3, name: "Aldi", slug: "aldi", websiteURL: strPtr("https://www.aldi-now.ch")},
		4: {id: 4, name: "Lidl", slug: "lidl", websiteURL: strPtr("https://www.lidl.ch")},
		5: {id: 5, name: "Denner", slug: "denner", websiteURL: strPtr("https://www.denner.ch")},
	}

	adjectives := []string{"Bio", "Schweizer", "Frisch", "Naturaplan", "M-Budget", "Prix Garantie", "Alpen", "Vollkorn", "Classic", "Extra"}
	nouns := []string{"Vollmilch", "Butterzopf", "Emmentaler", "Freilandeier", "Ruchbrot", "Joghurt", "Pasta", "Tomaten", "Aepfel", "Kaffee", "Schokolade", "Haferflocken", "Kaese", "Mineralwasser", "Olivenoel"}
	brands := []string{"Migros Bio", "Naturaplan", "Emmi", "Zweifel", "Lindt", "Cailler", "Thomy", "Hero"}
	units := []string{"piece", "liter", "kg", "pack"}

	cat := &synthCatalog{
		stores:          stores,
		products:        make([]synthProduct, 0, numProducts),
		productsByID:    make(map[int]synthProduct, numProducts),
		productsByEAN:   make(map[string]synthProduct, numProducts),
		pricesByProduct: make(map[int][]synthStoreProduct, numProducts),
		lists:           make(map[int]synthList),
		listItems:       make(map[int][]synthListItem),
		nextListID:      10,
		nextItemID:      10000,
	}

	spID := 1
	for i := 1; i <= numProducts; i++ {
		adj := adjectives[(i-1)%len(adjectives)]
		noun := nouns[((i-1)/len(adjectives))%len(nouns)]
		variant := (i - 1) / (len(adjectives) * len(nouns))
		name := fmt.Sprintf("%s %s %03d", adj, noun, i)
		if variant > 0 {
			name = fmt.Sprintf("%s %s Reserve %03d", adj, noun, i)
		}
		brand := brands[i%len(brands)]
		ean := fmt.Sprintf("7610000%06d", i)
		unit := units[i%len(units)]
		qty := 0.5 + float64(i%4)*0.25
		img := fmt.Sprintf("https://cdn.example.ch/p/%d.jpg", i)

		p := synthProduct{
			id:           i,
			name:         name,
			brand:        strPtr(brand),
			categoryID:   intPtr((i % 12) + 1),
			ean:          strPtr(ean),
			unit:         unit,
			unitQuantity: floatPtr(qty),
			imageURL:     strPtr(img),
			tokens:       simpleTokens(name),
		}

		// Keep synthetic products realistic: every 25th product has nullable metadata
		// omitted (outside the first 50 so baseline vs upgraded parity benchmarks scan same rows
		// when comparing non-null datasets, while integration tests explicitly exercise NULL rows).
		if i > numProducts-10 {
			p.brand = nil
			p.imageURL = nil
		}

		cat.products = append(cat.products, p)
		cat.productsByID[p.id] = p
		if p.ean != nil {
			cat.productsByEAN[*p.ean] = p
		}

		// Generate deterministic prices across all 5 Swiss stores
		basePrice := 1.20 + float64((i*37)%1800)/100.0
		for storeID := 1; storeID <= 5; storeID++ {
			// deterministic price spread so different stores win for different items
			delta := float64(((i*7 + storeID*13) % 9)) * 0.15
			price := math.Round((basePrice+delta)*100) / 100
			url := fmt.Sprintf("https://%s.example.ch/p/%d", stores[storeID].slug, i)
			sp := synthStoreProduct{
				id:            spID,
				productID:     p.id,
				storeID:       storeID,
				currentPrice:  price,
				currency:      "CHF",
				inStock:       true,
				productURL:    strPtr(url),
				lastScrapedAt: now.Add(-time.Duration(storeID) * time.Hour),
			}
			cat.storeProducts = append(cat.storeProducts, sp)
			cat.pricesByProduct[p.id] = append(cat.pricesByProduct[p.id], sp)

			// Add 3 price history points for the first 20 products
			if i <= 20 {
				for d := 20; d >= 0; d -= 10 {
					cat.priceHistory = append(cat.priceHistory, synthPriceHistory{
						storeProductID: spID,
						price:          math.Round((price+float64(d)*0.01)*100) / 100,
						recordedAt:     now.AddDate(0, 0, -d),
					})
				}
			}
			spID++
		}
	}

	// Create basket #1 with `basketItems` linked products
	cat.lists[1] = synthList{
		id:        1,
		name:      "Weekly Swiss Basket",
		createdAt: now,
	}
	items := make([]synthListItem, 0, basketItems)
	for i := 1; i <= basketItems && i <= numProducts; i++ {
		p := cat.products[i-1]
		items = append(items, synthListItem{
			id:        i,
			listID:    1,
			productID: intPtr(p.id),
			name:      p.name,
			quantity:  1,
			unit:      strPtr("pack"), // one pack each, whatever the pack holds
			checked:   false,
		})
	}
	cat.listItems[1] = items

	return cat
}

var (
	synthDriverOnce sync.Once
	synthRegistryMu sync.RWMutex
	synthRegistry   = map[string]*synthCatalog{}
	synthDSNSeq     atomic.Int64
)

func openSynthDB(cat *synthCatalog) *sql.DB {
	synthDriverOnce.Do(func() {
		sql.Register("synthpg", &synthDriver{})
	})
	dsn := fmt.Sprintf("synth-%d", synthDSNSeq.Add(1))
	synthRegistryMu.Lock()
	synthRegistry[dsn] = cat
	synthRegistryMu.Unlock()

	db, err := sql.Open("synthpg", dsn)
	if err != nil {
		panic(err)
	}
	return db
}

type synthDriver struct{}

func (d *synthDriver) Open(name string) (driver.Conn, error) {
	synthRegistryMu.RLock()
	cat, ok := synthRegistry[name]
	synthRegistryMu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("unknown synth catalog: %s", name)
	}
	return &synthConn{cat: cat}, nil
}

type synthConn struct {
	cat *synthCatalog
}

func (c *synthConn) Prepare(query string) (driver.Stmt, error) {
	return nil, errors.New("prepare not used")
}
func (c *synthConn) Close() error              { return nil }
func (c *synthConn) Begin() (driver.Tx, error) { return nil, errors.New("tx not used") }

func toIntArg(v driver.Value) (int, error) {
	switch x := v.(type) {
	case int64:
		return int(x), nil
	case int:
		return x, nil
	case string:
		return strconv.Atoi(x)
	default:
		return 0, fmt.Errorf("cannot convert %T to int", v)
	}
}

func toFloatArg(v driver.Value) (float64, error) {
	switch x := v.(type) {
	case float64:
		return x, nil
	case int64:
		return float64(x), nil
	default:
		return 0, fmt.Errorf("cannot convert %T to float64", v)
	}
}

func nullableStr(p *string, coalesce bool) driver.Value {
	if p == nil {
		if coalesce {
			return ""
		}
		return nil
	}
	return *p
}

func nullableInt(p *int) driver.Value {
	if p == nil {
		return nil
	}
	return int64(*p)
}

func nullableFloat(p *float64) driver.Value {
	if p == nil {
		return nil
	}
	return *p
}

func normalizeSQL(q string) string {
	return strings.Join(strings.Fields(q), " ")
}

func (c *synthConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	c.cat.metrics.queriesExecuted.Add(1)
	if delay := c.cat.getQueryDelay(); delay > 0 {
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	nq := normalizeSQL(query)
	c.cat.mu.Lock()
	defer c.cat.mu.Unlock()

	if strings.HasPrefix(nq, "DELETE FROM shopping_list_items") {
		itemID, err := toIntArg(args[0].Value)
		if err != nil {
			return nil, err
		}
		var filterListID *int
		if len(args) >= 2 {
			lid, err := toIntArg(args[1].Value)
			if err != nil {
				return nil, err
			}
			filterListID = &lid
		}
		var affected int64
		for lid, items := range c.cat.listItems {
			if filterListID != nil && lid != *filterListID {
				continue
			}
			out := items[:0]
			for _, it := range items {
				if it.id == itemID {
					affected++
					continue
				}
				out = append(out, it)
			}
			c.cat.listItems[lid] = out
		}
		return driver.RowsAffected(affected), nil
	}
	return nil, fmt.Errorf("unsupported synth Exec SQL: %s", nq)
}

// roundNumericCents emulates PostgreSQL NUMERIC(10,2) * NUMERIC(10,3) ->
// (ROUND(product, 2) * 100)::BIGINT using exact zero-allocation integer arithmetic
// with half-away-from-zero rounding (matching PostgreSQL ROUND(numeric, int)).
func roundNumericCents(price, qty float64) int64 {
	priceCents := int64(math.Round(price * 100))
	qtyMillis := int64(math.Round(qty * 1000))
	prod := priceCents * qtyMillis
	if prod >= 0 {
		return (prod + 500) / 1000
	}
	return (prod - 500) / 1000
}

func (c *synthConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	c.cat.metrics.queriesExecuted.Add(1)
	if delay := c.cat.getQueryDelay(); delay > 0 {
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	nq := normalizeSQL(query)

	// Mutations with RETURNING
	if strings.HasPrefix(nq, "INSERT INTO shopping_lists") {
		c.cat.mu.Lock()
		defer c.cat.mu.Unlock()
		c.cat.nextListID++
		id := c.cat.nextListID
		name, _ := args[0].Value.(string)
		c.cat.lists[id] = synthList{id: id, name: name, createdAt: time.Now().UTC()}
		c.cat.listItems[id] = []synthListItem{}
		return c.wrapRows([]string{"id"}, [][]driver.Value{{int64(id)}}), nil
	}
	if strings.HasPrefix(nq, "INSERT INTO shopping_list_items") {
		c.cat.mu.Lock()
		defer c.cat.mu.Unlock()
		listID, err := toIntArg(args[0].Value)
		if err != nil {
			return nil, err
		}
		var prodID *int
		if args[1].Value != nil {
			pid, err := toIntArg(args[1].Value)
			if err != nil {
				return nil, err
			}
			prodID = &pid
		}
		name, _ := args[2].Value.(string)
		qty, _ := toFloatArg(args[3].Value)
		var unit *string
		if args[4].Value != nil {
			u, _ := args[4].Value.(string)
			unit = &u
		}
		c.cat.nextItemID++
		id := c.cat.nextItemID
		c.cat.listItems[listID] = append(c.cat.listItems[listID], synthListItem{
			id:        id,
			listID:    listID,
			productID: prodID,
			name:      name,
			quantity:  qty,
			unit:      unit,
			checked:   false,
		})
		return c.wrapRows([]string{"id"}, [][]driver.Value{{int64(id)}}), nil
	}

	c.cat.mu.RLock()
	defer c.cat.mu.RUnlock()

	if query == receiptSQL {
		id, err := toIntArg(args[0].Value)
		if err != nil { return nil, err }
		return c.receiptRows(id)
	}

	// 1. Upgraded ListHandler.Optimize (CTE with LEFT JOIN on in-stock CHF offers,
	// ROW_NUMBER + MAX partitioned by sli.id, raw amounts and prices for Go to convert,
	// excluding checked=true items, preserving unpriced linked items as store_id=NULL)
	if strings.HasPrefix(nq, "WITH ranked AS") && strings.Contains(nq, "FROM shopping_list_items sli") {
		listID, err := toIntArg(args[0].Value)
		if err != nil {
			return nil, err
		}
		filterUnchecked := strings.Contains(nq, "sli.checked = false")
		filterInStock := strings.Contains(nq, "sp.in_stock = true")
		filterCHF := strings.Contains(nq, "sp.currency = 'CHF'")
		items := c.cat.listItems[listID]

		type winRow struct {
			itemID       int
			itemName     string
			priced       bool
			storeID      int
			storeName    string
			storeSlug    string
			qty          float64
			unit         string
			unitCents    int64
			maxUnitCents int64
			product      synthProduct
		}
		winners := make([]winRow, 0, len(items))

		for _, it := range items {
			if it.productID == nil {
				continue
			}
			if filterUnchecked && it.checked {
				continue
			}
			qty := it.quantity
			if qty <= 0 {
				qty = 1
			}

			var eligible []synthStoreProduct
			for _, sp := range c.cat.pricesByProduct[*it.productID] {
				c.cat.metrics.rowsEvaluated.Add(1)
				if filterInStock && !sp.inStock {
					continue
				}
				if filterCHF && sp.currency != "CHF" {
					continue
				}
				eligible = append(eligible, sp)
			}

			if len(eligible) == 0 {
				winners = append(winners, winRow{
					itemID:   it.id,
					itemName: it.name,
					priced:   false,
				})
				continue
			}

			sort.Slice(eligible, func(i, j int) bool {
				if eligible[i].currentPrice != eligible[j].currentPrice {
					return eligible[i].currentPrice < eligible[j].currentPrice
				}
				return eligible[i].storeID < eligible[j].storeID
			})
			bestSP := eligible[0]
			maxUnitPrice := eligible[len(eligible)-1].currentPrice
			st := c.cat.stores[bestSP.storeID]

			winners = append(winners, winRow{
				itemID:       it.id,
				itemName:     it.name,
				priced:       true,
				storeID:      st.id,
				storeName:    st.name,
				storeSlug:    st.slug,
				qty:          qty,
				unit:         nullableStr(it.unit, true).(string),
				unitCents:    roundNumericCents(bestSP.currentPrice, 1),
				maxUnitCents: roundNumericCents(maxUnitPrice, 1),
				product:      c.cat.productsByID[*it.productID],
			})
		}

		sort.Slice(winners, func(i, j int) bool {
			if winners[i].priced != winners[j].priced {
				return winners[i].priced // NULLS LAST
			}
			if winners[i].priced && winners[i].storeID != winners[j].storeID {
				return winners[i].storeID < winners[j].storeID
			}
			if winners[i].itemName != winners[j].itemName {
				return winners[i].itemName < winners[j].itemName
			}
			return winners[i].itemID < winners[j].itemID
		})

		rows := make([][]driver.Value, 0, len(winners))
		for _, w := range winners {
			if !w.priced {
				rows = append(rows, []driver.Value{w.itemName, nil, nil, nil, float64(1), "", "", nil, nil, nil})
			} else {
				rows = append(rows, []driver.Value{
					w.itemName, int64(w.storeID), w.storeName, w.storeSlug,
					w.qty, w.unit, w.product.unit, nullableFloat(w.product.unitQuantity), w.unitCents, w.maxUnitCents,
				})
			}
		}
		return c.wrapRows(
			[]string{"item_name", "store_id", "store_name", "store_slug", "quantity", "unit", "product_unit", "pack_size", "unit_cents", "max_unit_cents"},
			rows,
		), nil
	}

	// 2. Baseline ListHandler.Optimize (returns all N*S rows)
	if strings.Contains(nq, "FROM shopping_list_items sli JOIN store_products sp") {
		listID, err := toIntArg(args[0].Value)
		if err != nil {
			return nil, err
		}
		items := c.cat.listItems[listID]
		type rawRow struct {
			itemID    int
			itemName  string
			productID int
			storeID   int
			storeName string
			storeSlug string
			price     float64
			currency  string
		}
		var all []rawRow
		for _, it := range items {
			if it.productID == nil {
				continue
			}
			for _, sp := range c.cat.pricesByProduct[*it.productID] {
				c.cat.metrics.rowsEvaluated.Add(1)
				st := c.cat.stores[sp.storeID]
				all = append(all, rawRow{
					itemID:    it.id,
					itemName:  it.name,
					productID: *it.productID,
					storeID:   st.id,
					storeName: st.name,
					storeSlug: st.slug,
					price:     sp.currentPrice,
					currency:  sp.currency,
				})
			}
		}
		sort.Slice(all, func(i, j int) bool {
			if all[i].itemID != all[j].itemID {
				return all[i].itemID < all[j].itemID
			}
			if all[i].price != all[j].price {
				return all[i].price < all[j].price
			}
			return all[i].storeID < all[j].storeID
		})
		rows := make([][]driver.Value, 0, len(all))
		for _, r := range all {
			rows = append(rows, []driver.Value{
				r.itemName, int64(r.productID), int64(r.storeID), r.storeName, r.storeSlug, r.price, r.currency,
			})
		}
		return c.wrapRows(
			[]string{"name", "product_id", "id", "name", "slug", "current_price", "currency"},
			rows,
		), nil
	}

	// 3. Upgraded ListHandler.Get (single LEFT JOIN)
	if strings.Contains(nq, "FROM shopping_lists sl LEFT JOIN shopping_list_items sli") {
		listID, err := toIntArg(args[0].Value)
		if err != nil {
			return nil, err
		}
		list, ok := c.cat.lists[listID]
		if !ok {
			return c.wrapRows([]string{"id", "name", "created_at", "item_id", "product_id", "item_name", "quantity", "unit", "checked"}, nil), nil
		}
		items := append([]synthListItem(nil), c.cat.listItems[listID]...)
		sort.Slice(items, func(i, j int) bool { return items[i].id < items[j].id })
		if len(items) == 0 {
			c.cat.metrics.rowsEvaluated.Add(1)
			return c.wrapRows(
				[]string{"id", "name", "created_at", "item_id", "product_id", "item_name", "quantity", "unit", "checked"},
				[][]driver.Value{{int64(list.id), list.name, list.createdAt, nil, nil, nil, nil, nil, nil}},
			), nil
		}
		rows := make([][]driver.Value, 0, len(items))
		for _, it := range items {
			c.cat.metrics.rowsEvaluated.Add(1)
			rows = append(rows, []driver.Value{
				int64(list.id), list.name, list.createdAt,
				int64(it.id), nullableInt(it.productID), it.name, it.quantity, nullableStr(it.unit, false), it.checked,
			})
		}
		return c.wrapRows(
			[]string{"id", "name", "created_at", "item_id", "product_id", "item_name", "quantity", "unit", "checked"},
			rows,
		), nil
	}

	// 4. Baseline ListHandler.Get query 1
	if strings.HasPrefix(nq, "SELECT id, name, created_at FROM shopping_lists WHERE id = $1") {
		listID, err := toIntArg(args[0].Value)
		if err != nil {
			return nil, err
		}
		list, ok := c.cat.lists[listID]
		if !ok {
			return c.wrapRows([]string{"id", "name", "created_at"}, nil), nil
		}
		c.cat.metrics.rowsEvaluated.Add(1)
		return c.wrapRows([]string{"id", "name", "created_at"}, [][]driver.Value{{int64(list.id), list.name, list.createdAt}}), nil
	}

	// 5. Baseline ListHandler.Get query 2
	if strings.HasPrefix(nq, "SELECT id, product_id, name, quantity, unit, checked FROM shopping_list_items WHERE list_id = $1") {
		listID, err := toIntArg(args[0].Value)
		if err != nil {
			return nil, err
		}
		items := append([]synthListItem(nil), c.cat.listItems[listID]...)
		sort.Slice(items, func(i, j int) bool { return items[i].id < items[j].id })
		rows := make([][]driver.Value, 0, len(items))
		for _, it := range items {
			c.cat.metrics.rowsEvaluated.Add(1)
			rows = append(rows, []driver.Value{
				int64(it.id), nullableInt(it.productID), it.name, it.quantity, nullableStr(it.unit, false), it.checked,
			})
		}
		return c.wrapRows([]string{"id", "product_id", "name", "quantity", "unit", "checked"}, rows), nil
	}

	// 6. Upgraded ProductHandler.GetByBarcode (single LEFT JOIN)
	if strings.Contains(nq, "FROM products p LEFT JOIN store_products sp") && strings.Contains(nq, "WHERE p.ean = $1") {
		ean, _ := args[0].Value.(string)
		coalesce := strings.Contains(nq, "COALESCE(")
		p, ok := c.cat.productsByEAN[ean]
		if !ok {
			return c.wrapRows(make([]string, 16), nil), nil
		}
		prices := append([]synthStoreProduct(nil), c.cat.pricesByProduct[p.id]...)
		sort.Slice(prices, func(i, j int) bool {
			if prices[i].currentPrice != prices[j].currentPrice {
				return prices[i].currentPrice < prices[j].currentPrice
			}
			return prices[i].storeID < prices[j].storeID
		})
		if len(prices) == 0 {
			c.cat.metrics.rowsEvaluated.Add(1)
			return c.wrapRows(make([]string, 16), [][]driver.Value{{
				int64(p.id), p.name, nullableStr(p.brand, coalesce), nullableInt(p.categoryID),
				nullableStr(p.ean, coalesce), p.unit, nullableFloat(p.unitQuantity), nullableStr(p.imageURL, coalesce),
				nil, nil, nil, nil, nil, nil, nil, nil,
			}}), nil
		}
		rows := make([][]driver.Value, 0, len(prices))
		for _, sp := range prices {
			c.cat.metrics.rowsEvaluated.Add(1)
			st := c.cat.stores[sp.storeID]
			rows = append(rows, []driver.Value{
				int64(p.id), p.name, nullableStr(p.brand, coalesce), nullableInt(p.categoryID),
				nullableStr(p.ean, coalesce), p.unit, nullableFloat(p.unitQuantity), nullableStr(p.imageURL, coalesce),
				int64(st.id), st.name, st.slug, sp.currentPrice, sp.currency, sp.inStock,
				nullableStr(sp.productURL, coalesce), sp.lastScrapedAt,
			})
		}
		return c.wrapRows(make([]string, 16), rows), nil
	}

	// 7. ProductHandler.List (with or without full-text search)
	if strings.Contains(nq, "FROM products") && strings.Contains(nq, "LIMIT ") {
		coalesce := strings.Contains(nq, "COALESCE(")
		hasSearch := strings.Contains(nq, "plainto_tsquery")
		var queryStr string
		var limit, offset int
		var err error
		if hasSearch {
			queryStr, _ = args[0].Value.(string)
			limit, err = toIntArg(args[1].Value)
			if err != nil {
				return nil, err
			}
			offset, err = toIntArg(args[2].Value)
			if err != nil {
				return nil, err
			}
		} else {
			limit, err = toIntArg(args[0].Value)
			if err != nil {
				return nil, err
			}
			offset, err = toIntArg(args[1].Value)
			if err != nil {
				return nil, err
			}
		}
		if limit < 0 || offset < 0 {
			return nil, errors.New("pq: LIMIT/OFFSET must not be negative")
		}
		matched := make([]synthProduct, 0, len(c.cat.products))
		for _, p := range c.cat.products {
			c.cat.metrics.rowsEvaluated.Add(1)
			if !hasSearch || matchesPlainToTSQuery(p.tokens, queryStr) {
				matched = append(matched, p)
			}
		}
		sort.Slice(matched, func(i, j int) bool {
			if matched[i].name != matched[j].name {
				return matched[i].name < matched[j].name
			}
			return matched[i].id < matched[j].id
		})
		if offset >= len(matched) {
			return c.wrapRows(make([]string, 8), nil), nil
		}
		end := offset + limit
		if end > len(matched) {
			end = len(matched)
		}
		page := matched[offset:end]
		rows := make([][]driver.Value, 0, len(page))
		for _, p := range page {
			rows = append(rows, []driver.Value{
				int64(p.id), p.name, nullableStr(p.brand, coalesce), nullableInt(p.categoryID),
				nullableStr(p.ean, coalesce), p.unit, nullableFloat(p.unitQuantity), nullableStr(p.imageURL, coalesce),
			})
		}
		return c.wrapRows(make([]string, 8), rows), nil
	}

	// 8. ProductHandler.Get by ID
	if strings.Contains(nq, "FROM products WHERE id = $1") {
		coalesce := strings.Contains(nq, "COALESCE(")
		pid, err := toIntArg(args[0].Value)
		if err != nil {
			return nil, err
		}
		p, ok := c.cat.productsByID[pid]
		if !ok {
			return c.wrapRows(make([]string, 8), nil), nil
		}
		c.cat.metrics.rowsEvaluated.Add(1)
		return c.wrapRows(make([]string, 8), [][]driver.Value{{
			int64(p.id), p.name, nullableStr(p.brand, coalesce), nullableInt(p.categoryID),
			nullableStr(p.ean, coalesce), p.unit, nullableFloat(p.unitQuantity), nullableStr(p.imageURL, coalesce),
		}}), nil
	}

	// 9. Baseline ProductHandler.GetByBarcode query 1
	if strings.Contains(nq, "FROM products WHERE ean = $1") {
		coalesce := strings.Contains(nq, "COALESCE(")
		ean, _ := args[0].Value.(string)
		p, ok := c.cat.productsByEAN[ean]
		if !ok {
			return c.wrapRows(make([]string, 8), nil), nil
		}
		c.cat.metrics.rowsEvaluated.Add(1)
		return c.wrapRows(make([]string, 8), [][]driver.Value{{
			int64(p.id), p.name, nullableStr(p.brand, coalesce), nullableInt(p.categoryID),
			nullableStr(p.ean, coalesce), p.unit, nullableFloat(p.unitQuantity), nullableStr(p.imageURL, coalesce),
		}}), nil
	}

	// 10. ProductHandler.ComparePrice / Baseline GetByBarcode query 2
	if strings.Contains(nq, "FROM store_products sp JOIN stores s") && strings.Contains(nq, "WHERE sp.product_id = $1") {
		coalesce := strings.Contains(nq, "COALESCE(")
		includeWebsite := strings.Contains(nq, "s.website_url")
		pid, err := toIntArg(args[0].Value)
		if err != nil {
			return nil, err
		}
		prices := append([]synthStoreProduct(nil), c.cat.pricesByProduct[pid]...)
		sort.Slice(prices, func(i, j int) bool {
			if prices[i].currentPrice != prices[j].currentPrice {
				return prices[i].currentPrice < prices[j].currentPrice
			}
			return prices[i].storeID < prices[j].storeID
		})
		rows := make([][]driver.Value, 0, len(prices))
		for _, sp := range prices {
			c.cat.metrics.rowsEvaluated.Add(1)
			st := c.cat.stores[sp.storeID]
			if includeWebsite {
				rows = append(rows, []driver.Value{
					int64(st.id), st.name, st.slug, nullableStr(st.websiteURL, coalesce),
					sp.currentPrice, sp.currency, sp.inStock, nullableStr(sp.productURL, coalesce), sp.lastScrapedAt,
				})
			} else {
				rows = append(rows, []driver.Value{
					int64(st.id), st.name, st.slug,
					sp.currentPrice, sp.currency, sp.inStock, nullableStr(sp.productURL, coalesce), sp.lastScrapedAt,
				})
			}
		}
		cols := 8
		if includeWebsite {
			cols = 9
		}
		return c.wrapRows(make([]string, cols), rows), nil
	}

	// 11. ProductHandler.PriceHistory
	if strings.Contains(nq, "FROM price_history ph") {
		pid, err := toIntArg(args[0].Value)
		if err != nil {
			return nil, err
		}
		days, err := toIntArg(args[1].Value)
		if err != nil {
			return nil, err
		}
		cutoff := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC).AddDate(0, 0, -days)
		spStore := map[int]string{}
		for _, sp := range c.cat.pricesByProduct[pid] {
			spStore[sp.id] = c.cat.stores[sp.storeID].name
		}
		type hRow struct {
			price      float64
			recordedAt time.Time
			storeName  string
		}
		var hist []hRow
		for _, ph := range c.cat.priceHistory {
			c.cat.metrics.rowsEvaluated.Add(1)
			if sName, ok := spStore[ph.storeProductID]; ok && !ph.recordedAt.Before(cutoff) {
				hist = append(hist, hRow{price: ph.price, recordedAt: ph.recordedAt, storeName: sName})
			}
		}
		sort.Slice(hist, func(i, j int) bool { return hist[i].recordedAt.Before(hist[j].recordedAt) })
		rows := make([][]driver.Value, 0, len(hist))
		for _, h := range hist {
			rows = append(rows, []driver.Value{h.price, h.recordedAt, h.storeName})
		}
		return c.wrapRows([]string{"price", "recorded_at", "name"}, rows), nil
	}

	return nil, fmt.Errorf("unsupported synth Query SQL: %s", nq)
}

func (c *synthConn) wrapRows(cols []string, data [][]driver.Value) driver.Rows {
	c.cat.metrics.rowsReturned.Add(int64(len(data)))
	return &synthRows{cols: cols, data: data}
}

type synthRows struct {
	cols []string
	data [][]driver.Value
	idx  int
}

func (r *synthRows) Columns() []string { return r.cols }
func (r *synthRows) Close() error      { return nil }
func (r *synthRows) Next(dest []driver.Value) error {
	if r.idx >= len(r.data) {
		return io.EOF
	}
	copy(dest, r.data[r.idx])
	r.idx++
	return nil
}
