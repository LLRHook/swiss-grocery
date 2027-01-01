package handlers

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sort"
	"time"

	"github.com/gofiber/fiber/v3"
)

// The first offer on each line is the optimizer's choice. The remaining
// offers allow switching stores locally without another database read.
type receiptOffer struct {
	StoreID       int        `json:"store_id"`
	Store         string     `json:"store"`
	UnitCents     int64      `json:"unit_cents"`
	LineCents     int64      `json:"line_cents"`
	LastScrapedAt *time.Time `json:"last_scraped_at"`
}

type receiptLine struct {
	ItemID    int     `json:"item_id"`
	ProductID *int    `json:"product_id"`
	Name      string  `json:"name"`
	Quantity  float64 `json:"quantity"`
	Unit      string  `json:"unit"`
	// What one unit_cents buys and how many of those the line is charged for.
	// Both are absent from lines without a price.
	PriceUnit string  `json:"price_unit,omitempty"`
	Charged   float64 `json:"charged_quantity,omitempty"`
	// The product has offers, but this unit cannot be converted into its packs.
	UnitMismatch bool           `json:"unit_mismatch,omitempty"`
	Offers       []receiptOffer `json:"offers"`
}

type storeComparison struct {
	StoreID  int    `json:"store_id"`
	Store    string `json:"store"`
	Priced   int    `json:"priced"`
	Subtotal int64  `json:"subtotal_cents"`
	// Only meaningful when every line in the mixed-store subtotal is present.
	Extra *int64 `json:"extra_cents"`
}

type basketReceipt struct {
	ListID   int                `json:"list_id"`
	Name     string             `json:"name"`
	Currency string             `json:"currency"`
	Lines    []receiptLine      `json:"lines"`
	Priced   int                `json:"priced"`
	Subtotal *int64             `json:"subtotal_cents"`
	Stores   []*storeComparison `json:"stores"`
}

// Keep one result row per unchecked line, including free text and products
// without offers. The outer list row distinguishes empty lists from unknown IDs.
const receiptSQL = `SELECT sl.name, sli.id, sli.product_id, COALESCE(sli.name, ''),
	CASE WHEN sli.quantity > 0 THEN sli.quantity ELSE 1::NUMERIC END,
	COALESCE(sli.unit, ''), COALESCE(p.unit, ''), p.unit_quantity,
	COALESCE(json_agg(json_build_object(
		'store_id', s.id, 'store', s.name,
		'unit_cents', (sp.current_price * 100)::BIGINT,
		'last_scraped_at', sp.last_scraped_at
	) ORDER BY sp.current_price, s.id) FILTER (WHERE s.id IS NOT NULL), '[]') AS offers
	FROM shopping_lists sl
	LEFT JOIN shopping_list_items sli ON sli.list_id = sl.id AND sli.checked = false
	LEFT JOIN products p ON p.id = sli.product_id
	LEFT JOIN store_products sp ON sp.product_id = sli.product_id
		AND sp.in_stock = true AND sp.currency = 'CHF'
	LEFT JOIN stores s ON s.id = sp.store_id
	WHERE sl.id = $1
	GROUP BY sl.id, sli.id, p.id
	ORDER BY sli.id`

// Receipt compares the same remaining basket across eligible stores.
func (h *ListHandler) Receipt(c fiber.Ctx) error {
	id, err := parsePositiveID(c.Params("id"))
	if err != nil || id > 2147483647 {
		return c.Status(400).JSON(fiber.Map{"error": "invalid list id"})
	}
	c.Set(fiber.HeaderCacheControl, "no-store")
	payload, err := h.receiptCache.GetOrLoad(c.Context(), id, func(ctx context.Context) ([]byte, error) {
		return h.loadReceipt(ctx, id)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return c.Status(404).JSON(fiber.Map{"error": "list not found"})
	}
	if err != nil {
		return c.Status(500).JSON(fiber.Map{"error": "failed to compare basket"})
	}
	return writeCachedJSON(c, payload)
}

func (h *ListHandler) loadReceipt(ctx context.Context, id int) ([]byte, error) {
	rows, err := h.db.QueryContext(ctx, receiptSQL, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	result := basketReceipt{ListID: id, Currency: "CHF", Lines: []receiptLine{}, Stores: []*storeComparison{}}
	found := false
	for rows.Next() {
		var itemID sql.NullInt64
		var line receiptLine
		var offers []byte
		var productUnit string
		var packSize sql.NullFloat64
		if err := rows.Scan(&result.Name, &itemID, &line.ProductID, &line.Name, &line.Quantity, &line.Unit, &productUnit, &packSize, &offers); err != nil {
			return nil, err
		}
		found = true
		if !itemID.Valid {
			continue
		}
		line.ItemID = int(itemID.Int64)
		if err := json.Unmarshal(offers, &line.Offers); err != nil {
			return nil, err
		}
		if len(line.Offers) > 0 {
			buy, ok := planPurchase(line.Quantity, line.Unit, productUnit, packSize)
			if ok {
				line.PriceUnit, line.Charged = buy.priceUnit, float64(buy.millis)/1000
				for i := range line.Offers {
					if line.Offers[i].LineCents, err = buy.priceCents(line.Offers[i].UnitCents); err != nil {
						return nil, err
					}
				}
			} else {
				line.UnitMismatch = true
				line.Offers = []receiptOffer{}
			}
		}
		for i, offer := range line.Offers {
			if offer.LastScrapedAt != nil {
				utc := offer.LastScrapedAt.UTC()
				line.Offers[i].LastScrapedAt = &utc
			}
		}
		result.Lines = append(result.Lines, line)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if !found {
		return nil, sql.ErrNoRows
	}
	if err := result.compare(); err != nil {
		return nil, err
	}
	return json.Marshal(result)
}

// Keep every amount exactly representable by JavaScript JSON clients.
func safeCents(n int64) bool { return n >= -(1<<53-1) && n <= 1<<53-1 }

func (r *basketReceipt) compare() error {
	var total int64
	byStore := make(map[int]*storeComparison)
	for _, line := range r.Lines {
		if len(line.Offers) == 0 {
			continue
		}
		r.Priced++
		for i, offer := range line.Offers {
			if !safeCents(offer.LineCents) {
				return errors.New("line exceeds exact cent range")
			}
			if i == 0 {
				total += offer.LineCents
				if !safeCents(total) {
					return errors.New("basket exceeds exact cent range")
				}
			}
			store := byStore[offer.StoreID]
			if store == nil {
				store = &storeComparison{StoreID: offer.StoreID, Store: offer.Store}
				r.Stores = append(r.Stores, store)
				byStore[offer.StoreID] = store
			}
			store.Priced++
			store.Subtotal += offer.LineCents
			if !safeCents(store.Subtotal) {
				return errors.New("store exceeds exact cent range")
			}
		}
	}
	if r.Priced > 0 {
		r.Subtotal = &total
	}
	for _, store := range r.Stores {
		if store.Priced == r.Priced {
			extra := store.Subtotal - total
			if !safeCents(extra) {
				return errors.New("difference exceeds exact cent range")
			}
			store.Extra = &extra
		}
	}
	// Never rank different sets of items by price.
	sort.Slice(r.Stores, func(i, j int) bool {
		a, b := r.Stores[i], r.Stores[j]
		if a.Priced != b.Priced {
			return a.Priced > b.Priced
		}
		if a.Priced == r.Priced && a.Subtotal != b.Subtotal {
			return a.Subtotal < b.Subtotal
		}
		return a.StoreID < b.StoreID
	})
	return nil
}
