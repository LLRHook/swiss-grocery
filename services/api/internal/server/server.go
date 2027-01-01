package server

import (
	"database/sql"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/middleware/cors"
	"github.com/gofiber/fiber/v3/middleware/logger"

	"github.com/LLRHook/swiss-grocery/services/api/internal/handlers"
)

// Options configures the HTTP server instance.
type Options struct {
	EnableLogger bool
	ListCache    handlers.ListCacheConfig
	ProductCache handlers.ProductCacheConfig
}

// DefaultOptions returns production defaults matching the API server configuration.
func DefaultOptions() Options {
	return Options{
		EnableLogger: true,
		ListCache:    handlers.DefaultListCacheConfig(),
		ProductCache: handlers.DefaultProductCacheConfig(),
	}
}

// New constructs the configured Fiber application and registers all API routes.
func New(db *sql.DB, opts Options) *fiber.App {
	app := fiber.New(fiber.Config{
		AppName: "Swiss Grocery API",
	})

	if opts.EnableLogger {
		app.Use(logger.New())
	}
	app.Use(cors.New())

	// Health check
	app.Get("/health", func(c fiber.Ctx) error {
		return c.JSON(fiber.Map{"status": "ok"})
	})

	// API routes
	api := app.Group("/api/v1")

	productHandler := handlers.NewProductHandlerWithCache(db, opts.ProductCache)
	api.Get("/products", productHandler.List)
	api.Get("/products/:id", productHandler.Get)
	api.Get("/products/barcode/:ean", productHandler.GetByBarcode)
	api.Get("/products/:id/prices", productHandler.ComparePrice)
	api.Get("/products/:id/history", productHandler.PriceHistory)

	listHandler := handlers.NewListHandlerWithCache(db, opts.ListCache)
	api.Post("/lists", listHandler.Create)
	api.Get("/lists/:id", listHandler.Get)
	api.Post("/lists/:id/items", listHandler.AddItem)
	api.Delete("/lists/:id/items/:itemId", listHandler.RemoveItem)
	api.Get("/lists/:id/optimize", listHandler.Optimize)
	api.Get("/lists/:id/receipt", listHandler.Receipt)

	recipeHandler := handlers.NewRecipeHandler(db)
	api.Get("/recipes", recipeHandler.List)
	api.Get("/recipes/:id", recipeHandler.Get)

	mealPlanHandler := handlers.NewMealPlanHandler(db)
	api.Post("/meal-plans", mealPlanHandler.Create)
	api.Get("/meal-plans/:id", mealPlanHandler.Get)
	api.Post("/meal-plans/:id/entries", mealPlanHandler.AddEntry)
	api.Post("/meal-plans/:id/generate-list", mealPlanHandler.GenerateList)

	return app
}
