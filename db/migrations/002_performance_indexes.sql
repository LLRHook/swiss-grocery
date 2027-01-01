-- Targeted indexes for shopping basket optimization, list retrieval,
-- product catalog browsing, barcode/price comparison, and meal plans.

-- Accelerates unsearched catalog browsing (ORDER BY name ASC, id ASC LIMIT/OFFSET)
CREATE INDEX IF NOT EXISTS idx_products_name_btree
    ON products(name ASC, id ASC);

-- Accelerates price comparisons and barcode lookups across all store offers
CREATE INDEX IF NOT EXISTS idx_store_products_product_price
    ON store_products(product_id, current_price ASC, store_id ASC);

-- Partial index directly matching Optimize's in-stock CHF offer join filter
CREATE INDEX IF NOT EXISTS idx_store_products_available_chf
    ON store_products(product_id, current_price ASC, store_id ASC)
    WHERE in_stock = true AND currency = 'CHF';

-- Accelerates GET /api/v1/lists/:id item lookups
CREATE INDEX IF NOT EXISTS idx_shopping_list_items_list_id
    ON shopping_list_items(list_id, id ASC);

-- Partial index directly matching GET /api/v1/lists/:id/optimize filter
-- (linked, unpurchased items only)
CREATE INDEX IF NOT EXISTS idx_shopping_list_items_list_linked
    ON shopping_list_items(list_id, product_id, id ASC)
    WHERE product_id IS NOT NULL AND checked = false;

-- Accelerates recipe detail and meal plan queries
CREATE INDEX IF NOT EXISTS idx_recipe_ingredients_recipe_id
    ON recipe_ingredients(recipe_id, id ASC);

CREATE INDEX IF NOT EXISTS idx_meal_plan_entries_plan_id
    ON meal_plan_entries(meal_plan_id, day_of_week ASC, meal_type ASC);
