-- A local import may have no observation time. Keep existing values intact.
ALTER TABLE store_products
    ALTER COLUMN last_scraped_at DROP DEFAULT,
    ALTER COLUMN last_scraped_at DROP NOT NULL;
