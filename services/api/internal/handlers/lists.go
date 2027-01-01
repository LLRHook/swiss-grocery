package handlers

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/LLRHook/swiss-grocery/services/api/internal/cache"
	"github.com/LLRHook/swiss-grocery/services/api/internal/models"
)

const (
	defaultListCacheEntries = 256
	defaultListCacheTTL     = 30 * time.Second
)

// ListCacheConfig configures bounded in-memory caching for shopping list reads
// and basket optimization. Setting MaxEntries <= 0 or TTL <= 0 disables caching.
type ListCacheConfig struct {
	MaxEntries int
	TTL        time.Duration
}

// DefaultListCacheConfig returns a conservative bounded cache configuration.
func DefaultListCacheConfig() ListCacheConfig {
	return ListCacheConfig{
		MaxEntries: defaultListCacheEntries,
		TTL:        defaultListCacheTTL,
	}
}

// parsePositiveID canonicalizes numeric route parameters (e.g., "01", " 1 ", "+1" -> 1)
// so string aliases never split cache keys or bypass write invalidation.
func parsePositiveID(raw string) (int, error) {
	id, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || id <= 0 {
		return 0, errors.New("invalid positive integer id")
	}
	return id, nil
}

type ListHandler struct {
	db            *sql.DB
	listCache     *cache.Cache[int, []byte]
	optimizeCache *cache.Cache[int, []byte]
	receiptCache  *cache.Cache[int, []byte]
}

func NewListHandler(db *sql.DB) *ListHandler {
	return NewListHandlerWithCache(db, DefaultListCacheConfig())
}

func NewListHandlerWithCache(db *sql.DB, cfg ListCacheConfig) *ListHandler {
	return &ListHandler{
		db:            db,
		listCache:     cache.New[int, []byte](cfg.MaxEntries, cfg.TTL),
		optimizeCache: cache.New[int, []byte](cfg.MaxEntries, cfg.TTL),
		receiptCache:  cache.New[int, []byte](cfg.MaxEntries, cfg.TTL),
	}
}

// CacheStats returns cache counters for list retrieval and basket optimization.
func (h *ListHandler) CacheStats() (listStats, optimizeStats cache.Stats) {
	return h.listCache.Stats(), h.optimizeCache.Stats()
}

// ClearCache purges all cached list and optimization entries and detaches any
// active in-flight loads.
func (h *ListHandler) ClearCache() {
	h.listCache.Clear()
	h.optimizeCache.Clear()
	h.receiptCache.Clear()
}

func (h *ListHandler) invalidateList(listID int) {
	if listID <= 0 {
		return
	}
	h.listCache.Delete(listID)
	h.optimizeCache.Delete(listID)
	h.receiptCache.Delete(listID)
}

func centsToCHF(cents int64) float64 {
	if cents == 0 {
		return 0
	}
	return float64(cents) / 100.0
}

func writeCachedJSON(c fiber.Ctx, payload []byte) error {
	c.Set(fiber.HeaderContentType, fiber.MIMEApplicationJSON)
	return c.Send(payload)
}

func (h *ListHandler) Create(c fiber.Ctx) error {
	var body struct {
		Name string `json:"name"`
	}
	if err := c.Bind().JSON(&body); err != nil {
		return c.Status(400).JSON(fiber.Map{"error": "invalid request body"})
	}
	if body.Name == "" {
		body.Name = "My List"
	}

	var id int
	err := h.db.QueryRowContext(
		c.Context(),
		`INSERT INTO shopping_lists (name) VALUES ($1) RETURNING id`, body.Name,
	).Scan(&id)
	if err != nil {
		return c.Status(500).JSON(fiber.Map{"error": "failed to create list"})
	}

	h.invalidateList(id)

	return c.Status(201).JSON(fiber.Map{"id": id, "name": body.Name})
}

func (h *ListHandler) Get(c fiber.Ctx) error {
	listID, err := parsePositiveID(c.Params("id"))
	if err != nil {
		return c.Status(400).JSON(fiber.Map{"error": "invalid list id"})
	}

	payload, err := h.listCache.GetOrLoad(c.Context(), listID, func(ctx context.Context) ([]byte, error) {
		rows, err := h.db.QueryContext(
			ctx,
			`SELECT sl.id, sl.name, sl.created_at,
			        sli.id, sli.product_id, sli.name, sli.quantity, sli.unit, sli.checked
			 FROM shopping_lists sl
			 LEFT JOIN shopping_list_items sli ON sli.list_id = sl.id
			 WHERE sl.id = $1
			 ORDER BY sli.id ASC`,
			listID,
		)
		if err != nil {
			return nil, err
		}
		defer rows.Close()

		var (
			list      models.ShoppingList
			found     bool
			itemID    sql.NullInt64
			productID sql.NullInt64
			itemName  sql.NullString
			quantity  sql.NullFloat64
			unit      sql.NullString
			checked   sql.NullBool
		)
		list.Items = make([]models.ShoppingListItem, 0, 16)

		for rows.Next() {
			if err := rows.Scan(
				&list.ID, &list.Name, &list.CreatedAt,
				&itemID, &productID, &itemName, &quantity, &unit, &checked,
			); err != nil {
				return nil, err
			}
			found = true

			if itemID.Valid {
				item := models.ShoppingListItem{
					ID:       int(itemID.Int64),
					Name:     itemName.String,
					Quantity: quantity.Float64,
					Unit:     unit.String,
					Checked:  checked.Bool,
				}
				if productID.Valid {
					pid := int(productID.Int64)
					item.ProductID = &pid
				}
				list.Items = append(list.Items, item)
			}
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		if !found {
			return nil, sql.ErrNoRows
		}

		return json.Marshal(list)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return c.Status(404).JSON(fiber.Map{"error": "list not found"})
	}
	if err != nil {
		return c.Status(500).JSON(fiber.Map{"error": "failed to get list"})
	}

	return writeCachedJSON(c, payload)
}

func (h *ListHandler) AddItem(c fiber.Ctx) error {
	listID, err := parsePositiveID(c.Params("id"))
	if err != nil {
		return c.Status(400).JSON(fiber.Map{"error": "invalid list id"})
	}

	var body struct {
		ProductID *int    `json:"product_id"`
		Name      string  `json:"name"`
		Quantity  float64 `json:"quantity"`
		Unit      string  `json:"unit"`
	}
	if err := c.Bind().JSON(&body); err != nil {
		return c.Status(400).JSON(fiber.Map{"error": "invalid request body"})
	}
	if body.Name == "" {
		return c.Status(400).JSON(fiber.Map{"error": "name is required"})
	}
	if body.Quantity <= 0 {
		body.Quantity = 1
	}

	var id int
	err = h.db.QueryRowContext(
		c.Context(),
		`INSERT INTO shopping_list_items (list_id, product_id, name, quantity, unit)
		 VALUES ($1, $2, $3, $4, $5) RETURNING id`,
		listID, body.ProductID, body.Name, body.Quantity, body.Unit,
	).Scan(&id)
	if err != nil {
		return c.Status(500).JSON(fiber.Map{"error": "failed to add item"})
	}

	h.invalidateList(listID)

	return c.Status(201).JSON(fiber.Map{"id": id})
}

func (h *ListHandler) RemoveItem(c fiber.Ctx) error {
	listID, err := parsePositiveID(c.Params("id"))
	if err != nil {
		return c.Status(400).JSON(fiber.Map{"error": "invalid list id"})
	}
	itemID, err := parsePositiveID(c.Params("itemId"))
	if err != nil {
		return c.Status(400).JSON(fiber.Map{"error": "invalid item id"})
	}

	_, err = h.db.ExecContext(
		c.Context(),
		`DELETE FROM shopping_list_items WHERE id = $1 AND list_id = $2`,
		itemID, listID,
	)
	if err != nil {
		return c.Status(500).JSON(fiber.Map{"error": "failed to remove item"})
	}

	h.invalidateList(listID)

	return c.JSON(fiber.Map{"deleted": true})
}

// Optimize finds the cheapest in-stock CHF store allocation for remaining
// unpurchased linked basket items.
//
// Intended semantics:
//   - Offer eligibility: considers only store_products with in_stock = true and
//     currency = 'CHF'. Unpurchased linked items with no eligible in-stock CHF
//     offer are counted in unpriced_linked_items so partial totals are explicit.
//   - Identity: partitioned by shopping_list_items.id so distinct products or
//     repeated line items sharing the same display name are each priced (or
//     counted unpriced) independently and never silently dropped.
//   - Quantities & exact rounding: amounts become whole packs of the product
//     (see planPurchase), then price * packs is rounded once per line in exact
//     int64 cents. Non-positive quantities default to 1. Lines whose unit cannot
//     be converted are left out of the total and counted in both
//     unpriced_linked_items and unit_mismatch_items.
//   - Purchased items: rows with checked = true are excluded from both store
//     plans and unpriced_linked_items because they are already bought.
//   - Ordering: deterministic store_id ASC, item_name ASC, item_id ASC; price
//     ties break on lowest store_id ASC.
func (h *ListHandler) Optimize(c fiber.Ctx) error {
	listID, err := parsePositiveID(c.Params("id"))
	if err != nil {
		return c.Status(400).JSON(fiber.Map{"error": "invalid list id"})
	}

	payload, err := h.optimizeCache.GetOrLoad(c.Context(), listID, func(ctx context.Context) ([]byte, error) {
		rows, err := h.db.QueryContext(
			ctx,
			`WITH ranked AS (
				SELECT
					sli.id AS item_id,
					sli.name AS item_name,
					s.id AS store_id,
					s.name AS store_name,
					s.slug AS store_slug,
					CASE WHEN sli.quantity > 0 THEN sli.quantity ELSE 1::NUMERIC END AS quantity,
					COALESCE(sli.unit, '') AS unit,
					COALESCE(p.unit, '') AS product_unit,
					p.unit_quantity AS pack_size,
					(sp.current_price * 100)::BIGINT AS unit_cents,
					(MAX(sp.current_price) OVER (PARTITION BY sli.id) * 100)::BIGINT AS max_unit_cents,
					ROW_NUMBER() OVER (
						PARTITION BY sli.id
						ORDER BY sp.current_price ASC NULLS LAST, s.id ASC NULLS LAST
					) AS rn
				FROM shopping_list_items sli
				LEFT JOIN products p ON p.id = sli.product_id
				LEFT JOIN store_products sp
					ON sp.product_id = sli.product_id
					AND sp.in_stock = true
					AND sp.currency = 'CHF'
				LEFT JOIN stores s ON s.id = sp.store_id
				WHERE sli.list_id = $1
				  AND sli.product_id IS NOT NULL
				  AND sli.checked = false
			)
			SELECT item_name, store_id, store_name, store_slug,
				quantity, unit, product_unit, pack_size, unit_cents, max_unit_cents
			FROM ranked
			WHERE rn = 1
			ORDER BY store_id ASC NULLS LAST, item_name ASC, item_id ASC`,
			listID,
		)
		if err != nil {
			return nil, err
		}
		defer rows.Close()

		plans := make([]models.StorePlan, 0, 5)
		var (
			totalCents          int64
			worstTotalCents     int64
			curStoreSubtotal    int64
			unpricedLinkedItems int
			unitMismatchItems   int
			curStoreID          = -1
			curIdx              = -1
			itemName            string
			storeID             sql.NullInt64
			storeName           sql.NullString
			storeSlug           sql.NullString
			quantity            float64
			unit                string
			productUnit         string
			packSize            sql.NullFloat64
			unitCents           sql.NullInt64
			maxUnitCents        sql.NullInt64
		)

		for rows.Next() {
			if err := rows.Scan(
				&itemName, &storeID, &storeName, &storeSlug,
				&quantity, &unit, &productUnit, &packSize, &unitCents, &maxUnitCents,
			); err != nil {
				return nil, err
			}

			if !storeID.Valid || !unitCents.Valid || !maxUnitCents.Valid {
				unpricedLinkedItems++
				continue
			}
			buy, ok := planPurchase(quantity, unit, productUnit, packSize)
			if !ok {
				unpricedLinkedItems++
				unitMismatchItems++
				continue
			}
			lc, err := buy.priceCents(unitCents.Int64)
			if err != nil {
				return nil, err
			}
			mlc, err := buy.priceCents(maxUnitCents.Int64)
			if err != nil {
				return nil, err
			}

			sid := int(storeID.Int64)
			if sid != curStoreID {
				if curIdx >= 0 {
					plans[curIdx].Subtotal = centsToCHF(curStoreSubtotal)
				}
				plans = append(plans, models.StorePlan{
					Store: models.Store{
						ID:   sid,
						Name: storeName.String,
						Slug: storeSlug.String,
					},
					Items: make([]models.OptimizedItem, 0, 8),
				})
				curStoreID = sid
				curIdx = len(plans) - 1
				curStoreSubtotal = 0
			}

			plans[curIdx].Items = append(plans[curIdx].Items, models.OptimizedItem{
				Name:  itemName,
				Price: centsToCHF(lc),
			})
			curStoreSubtotal += lc
			totalCents += lc
			worstTotalCents += mlc
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		if curIdx >= 0 {
			plans[curIdx].Subtotal = centsToCHF(curStoreSubtotal)
		}

		result := models.OptimizedPlan{
			TotalCost:           centsToCHF(totalCents),
			Currency:            "CHF",
			Savings:             centsToCHF(worstTotalCents - totalCents),
			UnpricedLinkedItems: unpricedLinkedItems,
			UnitMismatchItems:   unitMismatchItems,
			StorePlans:          plans,
		}

		return json.Marshal(result)
	})
	if err != nil {
		return c.Status(500).JSON(fiber.Map{"error": "failed to optimize"})
	}

	return writeCachedJSON(c, payload)
}
