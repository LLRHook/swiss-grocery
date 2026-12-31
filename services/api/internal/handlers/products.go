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
	defaultProductLimit     = 20
	maxProductLimit         = 100
	defaultHistoryDays      = 30
	maxHistoryDays          = 365
	defaultProductCacheSize = 512
	defaultProductCacheTTL  = 30 * time.Second
)

// ProductCacheConfig configures bounded in-memory caching for product search,
// barcode lookup, and price comparison endpoints.
type ProductCacheConfig struct {
	MaxEntries int
	TTL        time.Duration
}

// DefaultProductCacheConfig returns a conservative bounded cache configuration.
func DefaultProductCacheConfig() ProductCacheConfig {
	return ProductCacheConfig{
		MaxEntries: defaultProductCacheSize,
		TTL:        defaultProductCacheTTL,
	}
}

type productSearchKey struct {
	query  string
	limit  int
	offset int
}

func queryInt(c fiber.Ctx, key string, fallback int) int {
	v := c.Query(key, "")
	if v == "" {
		return fallback
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return fallback
	}
	return n
}

func clampInt(v, minVal, maxVal int) int {
	if v < minVal {
		return minVal
	}
	if v > maxVal {
		return maxVal
	}
	return v
}

func normalizeSearchQuery(q string) string {
	fields := strings.Fields(q)
	if len(fields) == 0 {
		return ""
	}
	if len(fields) == 1 {
		return strings.ToLower(fields[0])
	}
	return strings.ToLower(strings.Join(fields, " "))
}

type ProductHandler struct {
	db           *sql.DB
	searchCache  *cache.Cache[productSearchKey, []byte]
	barcodeCache *cache.Cache[string, []byte]
	priceCache   *cache.Cache[int, []byte]
}

func NewProductHandler(db *sql.DB) *ProductHandler {
	return NewProductHandlerWithCache(db, DefaultProductCacheConfig())
}

func NewProductHandlerWithCache(db *sql.DB, cfg ProductCacheConfig) *ProductHandler {
	return &ProductHandler{
		db:           db,
		searchCache:  cache.New[productSearchKey, []byte](cfg.MaxEntries, cfg.TTL),
		barcodeCache: cache.New[string, []byte](cfg.MaxEntries, cfg.TTL),
		priceCache:   cache.New[int, []byte](cfg.MaxEntries, cfg.TTL),
	}
}

// CacheStats returns cache counters for search, barcode, and price comparison caches.
func (h *ProductHandler) CacheStats() (searchStats, barcodeStats, priceStats cache.Stats) {
	return h.searchCache.Stats(), h.barcodeCache.Stats(), h.priceCache.Stats()
}

// List returns products with optional full-text search query, bounded pagination,
// and deterministic name ordering.
func (h *ProductHandler) List(c fiber.Ctx) error {
	query := normalizeSearchQuery(c.Query("q", ""))
	limit := clampInt(queryInt(c, "limit", defaultProductLimit), 1, maxProductLimit)
	offset := queryInt(c, "offset", 0)
	if offset < 0 {
		offset = 0
	}

	key := productSearchKey{
		query:  query,
		limit:  limit,
		offset: offset,
	}

	payload, err := h.searchCache.GetOrLoad(c.Context(), key, func(ctx context.Context) ([]byte, error) {
		var (
			rows *sql.Rows
			err  error
		)

		if query != "" {
			rows, err = h.db.QueryContext(
				ctx,
				`SELECT id, name, COALESCE(brand, ''), category_id, COALESCE(ean, ''),
				        unit, unit_quantity, COALESCE(image_url, '')
				 FROM products
				 WHERE to_tsvector('simple', name) @@ plainto_tsquery('simple', $1)
				 ORDER BY name ASC, id ASC
				 LIMIT $2 OFFSET $3`,
				query, limit, offset,
			)
		} else {
			rows, err = h.db.QueryContext(
				ctx,
				`SELECT id, name, COALESCE(brand, ''), category_id, COALESCE(ean, ''),
				        unit, unit_quantity, COALESCE(image_url, '')
				 FROM products
				 ORDER BY name ASC, id ASC
				 LIMIT $1 OFFSET $2`,
				limit, offset,
			)
		}
		if err != nil {
			return nil, err
		}
		defer rows.Close()

		products := make([]models.Product, 0, limit)
		var (
			id       int
			name     string
			brand    sql.NullString
			catID    sql.NullInt64
			ean      sql.NullString
			unit     string
			unitQty  sql.NullFloat64
			imageURL sql.NullString
		)
		for rows.Next() {
			if err := rows.Scan(
				&id, &name, &brand, &catID, &ean,
				&unit, &unitQty, &imageURL,
			); err != nil {
				return nil, err
			}
			p := models.Product{
				ID:       id,
				Name:     name,
				Brand:    brand.String,
				EAN:      ean.String,
				Unit:     unit,
				ImageURL: imageURL.String,
			}
			if catID.Valid {
				v := int(catID.Int64)
				p.CategoryID = &v
			}
			if unitQty.Valid {
				v := unitQty.Float64
				p.UnitQuantity = &v
			}
			products = append(products, p)
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}

		return json.Marshal(struct {
			Products []models.Product `json:"products"`
			Count    int              `json:"count"`
		}{
			Products: products,
			Count:    len(products),
		})
	})
	if err != nil {
		return c.Status(500).JSON(fiber.Map{"error": "failed to query products"})
	}

	return writeCachedJSON(c, payload)
}

// Get returns a single product by ID
func (h *ProductHandler) Get(c fiber.Ctx) error {
	productID, err := parsePositiveID(c.Params("id"))
	if err != nil {
		return c.Status(400).JSON(fiber.Map{"error": "invalid product id"})
	}

	var (
		p        models.Product
		brand    sql.NullString
		ean      sql.NullString
		imageURL sql.NullString
	)
	err = h.db.QueryRowContext(
		c.Context(),
		`SELECT id, name, COALESCE(brand, ''), category_id, COALESCE(ean, ''),
		        unit, unit_quantity, COALESCE(image_url, '')
		 FROM products WHERE id = $1`, productID,
	).Scan(&p.ID, &p.Name, &brand, &p.CategoryID, &ean, &p.Unit, &p.UnitQuantity, &imageURL)

	if errors.Is(err, sql.ErrNoRows) {
		return c.Status(404).JSON(fiber.Map{"error": "product not found"})
	}
	if err != nil {
		return c.Status(500).JSON(fiber.Map{"error": "failed to get product"})
	}

	p.Brand = brand.String
	p.EAN = ean.String
	p.ImageURL = imageURL.String

	return c.JSON(p)
}

// GetByBarcode looks up a product and its sorted store prices by EAN barcode
// in a single database query. EAN strings preserve leading zeros.
func (h *ProductHandler) GetByBarcode(c fiber.Ctx) error {
	ean := strings.TrimSpace(c.Params("ean"))

	payload, err := h.barcodeCache.GetOrLoad(c.Context(), ean, func(ctx context.Context) ([]byte, error) {
		rows, err := h.db.QueryContext(
			ctx,
			`SELECT p.id, p.name, COALESCE(p.brand, ''), p.category_id, COALESCE(p.ean, ''),
			        p.unit, p.unit_quantity, COALESCE(p.image_url, ''),
			        s.id, s.name, s.slug, sp.current_price, sp.currency, sp.in_stock,
			        COALESCE(sp.product_url, ''), sp.last_scraped_at
			 FROM products p
			 LEFT JOIN store_products sp ON sp.product_id = p.id
			 LEFT JOIN stores s ON s.id = sp.store_id
			 WHERE p.ean = $1
			 ORDER BY sp.current_price ASC, s.id ASC`,
			ean,
		)
		if err != nil {
			return nil, err
		}
		defer rows.Close()

		var (
			p           models.Product
			found       bool
			prodID      int
			prodName    string
			brand       sql.NullString
			catID       sql.NullInt64
			prodEAN     sql.NullString
			unit        string
			unitQty     sql.NullFloat64
			imageURL    sql.NullString
			storeID     sql.NullInt64
			storeName   sql.NullString
			storeSlug   sql.NullString
			price       sql.NullFloat64
			currency    sql.NullString
			inStock     sql.NullBool
			productURL  sql.NullString
			lastScraped sql.NullString
		)
		prices := make([]models.StorePrice, 0, 8)

		for rows.Next() {
			if err := rows.Scan(
				&prodID, &prodName, &brand, &catID, &prodEAN,
				&unit, &unitQty, &imageURL,
				&storeID, &storeName, &storeSlug, &price, &currency, &inStock,
				&productURL, &lastScraped,
			); err != nil {
				return nil, err
			}
			if !found {
				p = models.Product{
					ID:       prodID,
					Name:     prodName,
					Brand:    brand.String,
					EAN:      prodEAN.String,
					Unit:     unit,
					ImageURL: imageURL.String,
				}
				if catID.Valid {
					v := int(catID.Int64)
					p.CategoryID = &v
				}
				if unitQty.Valid {
					v := unitQty.Float64
					p.UnitQuantity = &v
				}
				found = true
			}
			if storeID.Valid {
				prices = append(prices, models.StorePrice{
					Store: models.Store{
						ID:   int(storeID.Int64),
						Name: storeName.String,
						Slug: storeSlug.String,
					},
					Price:       price.Float64,
					Currency:    currency.String,
					InStock:     inStock.Bool,
					ProductURL:  productURL.String,
					LastScraped: lastScraped.String,
				})
			}
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		if !found {
			return nil, sql.ErrNoRows
		}

		return json.Marshal(struct {
			Product models.Product      `json:"product"`
			Prices  []models.StorePrice `json:"prices"`
		}{
			Product: p,
			Prices:  prices,
		})
	})
	if errors.Is(err, sql.ErrNoRows) {
		return c.Status(404).JSON(fiber.Map{"error": "product not found for this barcode"})
	}
	if err != nil {
		return c.Status(500).JSON(fiber.Map{"error": "failed to get product"})
	}

	return writeCachedJSON(c, payload)
}

// ComparePrice returns prices across all stores for a product, sorted by price ascending.
func (h *ProductHandler) ComparePrice(c fiber.Ctx) error {
	productID, err := parsePositiveID(c.Params("id"))
	if err != nil {
		return c.Status(400).JSON(fiber.Map{"error": "invalid product id"})
	}

	payload, err := h.priceCache.GetOrLoad(c.Context(), productID, func(ctx context.Context) ([]byte, error) {
		rows, err := h.db.QueryContext(
			ctx,
			`SELECT s.id, s.name, s.slug, COALESCE(s.website_url, ''),
			        sp.current_price, sp.currency, sp.in_stock,
			        COALESCE(sp.product_url, ''), sp.last_scraped_at
			 FROM store_products sp
			 JOIN stores s ON s.id = sp.store_id
			 WHERE sp.product_id = $1
			 ORDER BY sp.current_price ASC, s.id ASC`,
			productID,
		)
		if err != nil {
			return nil, err
		}
		defer rows.Close()

		prices := make([]models.StorePrice, 0, 8)
		var (
			storeID     int
			storeName   string
			storeSlug   string
			websiteURL  sql.NullString
			price       float64
			currency    string
			inStock     bool
			productURL  sql.NullString
			lastScraped sql.NullString
		)
		for rows.Next() {
			if err := rows.Scan(
				&storeID, &storeName, &storeSlug, &websiteURL,
				&price, &currency, &inStock, &productURL, &lastScraped,
			); err != nil {
				return nil, err
			}
			prices = append(prices, models.StorePrice{
				Store: models.Store{
					ID:         storeID,
					Name:       storeName,
					Slug:       storeSlug,
					WebsiteURL: websiteURL.String,
				},
				Price:       price,
				Currency:    currency,
				InStock:     inStock,
				ProductURL:  productURL.String,
				LastScraped: lastScraped.String,
			})
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}

		return json.Marshal(struct {
			Prices []models.StorePrice `json:"prices"`
		}{
			Prices: prices,
		})
	})
	if err != nil {
		return c.Status(500).JSON(fiber.Map{"error": "failed to get prices"})
	}

	return writeCachedJSON(c, payload)
}

// PriceHistory returns historical prices for a product over a bounded lookback window.
func (h *ProductHandler) PriceHistory(c fiber.Ctx) error {
	productID, err := parsePositiveID(c.Params("id"))
	if err != nil {
		return c.Status(400).JSON(fiber.Map{"error": "invalid product id"})
	}
	days := clampInt(queryInt(c, "days", defaultHistoryDays), 1, maxHistoryDays)

	rows, err := h.db.QueryContext(
		c.Context(),
		`SELECT ph.price, ph.recorded_at, s.name
		 FROM price_history ph
		 JOIN store_products sp ON sp.id = ph.store_product_id
		 JOIN stores s ON s.id = sp.store_id
		 WHERE sp.product_id = $1
		   AND ph.recorded_at >= now() - make_interval(days => $2)
		 ORDER BY ph.recorded_at ASC`,
		productID, days,
	)
	if err != nil {
		return c.Status(500).JSON(fiber.Map{"error": "failed to get price history"})
	}
	defer rows.Close()

	history := make([]models.PricePoint, 0, 32)
	for rows.Next() {
		var pp models.PricePoint
		if err := rows.Scan(&pp.Price, &pp.RecordedAt, &pp.StoreName); err != nil {
			return c.Status(500).JSON(fiber.Map{"error": "failed to scan price history"})
		}
		history = append(history, pp)
	}
	if err := rows.Err(); err != nil {
		return c.Status(500).JSON(fiber.Map{"error": "failed to get price history"})
	}

	return c.JSON(fiber.Map{"history": history})
}
