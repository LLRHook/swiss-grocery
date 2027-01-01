# Swiss Grocery · Local basket comparison

Open the Expo app in `apps/mobile` to try **Saturday market**, an offline fictional basket. Use Node 24, run `npm ci` in that directory, then `npm run web -- --offline` to open it in a local browser. For a matching Expo SDK 58 development build, use `npx expo start --offline`. Select a store to see its quantities, unit prices, rounded lines, missing products and source times. **Share receipt** opens the system share sheet with the selected receipt as text. On the web, **Download receipt** saves a text file locally. The example stays labeled fictional.

To load an existing local basket, enter its list number and choose **Open list**. The app reads the local API on port 8080 at `127.0.0.1` in the local browser or iOS simulator or `10.0.2.2` on the Android emulator. Use a development build that permits local HTTP. The example needs no server. Switching stores makes no requests.

The client uses Expo SDK 58, React Native 0.88 and React 19.3. Run `npm test` to verify the receipt math and `npm run typecheck` to check the UI. `npm run export:web` creates a static build. Open `dist/index.html` directly for a file-only demo. Keep the `dist` folder intact. In this mode no list ID entry or API requests are available. Test the native share sheet on a device before releasing.

## Is another stop worth it?

Choose **Plan stops** and enter a flat CHF cost for each store after the first. With the example, try **0.59** and then **0.60**. At 59 cents, Birch and Cedar together cost CHF 7.41 including travel. At 60 cents the totals tie at CHF 7.42 and Birch wins on fewer stops. Pine's smaller basket never competes. **Download shopping list** on web or **Share shopping list** on mobile gives you one section per store, with two unpriced rows listed separately. Changing the fee stays on the device.

The planner compares sets of stores covering **all priced lines**. It uses the rounded line totals in the receipt, then assigns each line to its cheapest store in the set. It shows the cheapest option for each stop count that reduces the goods total. A new fee only reprices these options. If no store covers all priced lines, the planner shows the minimum number of stops instead of claiming a single-store saving. The fee model ignores distances, order of stops and discounts.

The exact search runs on snapshots with up to 12 stores and at most 2,500,000 combinations of priced lines and store subsets (`priced × 2^stores`). Larger baskets still support individual store comparisons. Clear the field or type more than two decimal places to see how the planner handles an invalid cost.

## Reproduce the example

With Go modules cached, run these commands in `services/api` with `GOMAXPROCS=2`. The first prints the response from an in-process Fiber request and checks it against [the mobile fixture](apps/mobile/demo.json). The second runs mobile presentation and sharing tests using Node 24.

```sh
go test -p 2 -count=1 -v -run 'TestBasketReceipt|TestReceiptEmptyMissingAndFree' ./internal/handlers
node --test --test-concurrency=1 ../../apps/mobile/receipt.test.mjs ../../apps/mobile/trip.test.mjs
```

For the actual SQL and HTTP router, set **SWISS_GROCERY_TEST_PG_DSN** only to a disposable local PostgreSQL 17 database with schema creation rights. Run the following from `services/api`. The test creates a scratch schema, applies all three migrations, seeds fictional rows, checks the response against the same fixture and drops the schema. It skips when the variable is unset.

```sh
go test -p 2 -count=1 -v -run '^TestPostgresReceipt$' ./internal/handlers
```

## Receipt contract

`GET /api/v1/lists/{id}/receipt` returns one JSON snapshot for a positive list number. Invalid IDs return 400 and missing lists return 404. For example, with the API running and local list 1 already populated, use `curl http://127.0.0.1:8080/api/v1/lists/1/receipt`.

- `lines` contains every unchecked list row in item ID order, including duplicate names. A null `product_id` means free text. An empty `offers` array on a linked item means there is no in-stock CHF listing, or that `unit_mismatch` is true. Missing lines stay visible and contribute no price.
- `offers` sorts by unit price, then store ID. The first offer is the mixed-store choice. Each offer reports `unit_cents`, `line_cents` and the stored `last_scraped_at` in UTC or null. The mobile app displays **Unknown** for missing times. [Migration 003](db/migrations/003_optional_offer_time.sql) removes automatic insertion timestamps. Older stored values may reflect import time. No timestamp guarantees current availability.
- Amounts become packs before pricing, as in `/optimize`. A pack holds `products.unit_quantity` of `products.unit`, so 600 g of a 500 g product costs two packs. Grams convert to kilograms, and millilitres to cl, dl and litres. Pieces convert to packs of pieces, such as 7 eggs to two boxes of 6. Each line rounds up to whole packs on its own. A product in `kg` without a pack size is loose produce and keeps its exact weight. A line in packs, bags, bottles and so on, or with no unit, multiplies the listing price directly.
- `price_unit` says what one `unit_cents` buys and `charged_quantity` how many the line is charged for. When a unit cannot be converted, such as grams of a product listed by the piece or any tablespoon, the line has `unit_mismatch: true`, no offers and no price, and the app says why. `/optimize` counts those lines in `unit_mismatch_items` as well as `unpriced_linked_items`. The app refuses prices from an older API that did not convert.
- Nonpositive quantities default to one. Each line rounds once to whole cents, half away from zero. All money fields use integer CHF cents. Half a unit at CHF 1.15 costs 58 cents and at CHF 2.01 costs 101 cents.
- `priced` counts lines, including repeated items separately. `subtotal_cents` is null for no priced lines, including an empty list. A priced line can cost zero. A subtotal is partial whenever `priced < lines.length`.
- `stores` lists stores with at least one eligible offer. Each subtotal covers that store's own priced lines. `extra_cents` is the difference from the mixed-store subtotal only when the store covers every priced line. Otherwise it is null. The example has three priced lines out of five. The mix costs CHF 6.82, Birch CHF 7.42 and Cedar CHF 8.32. Pine covers only one line, so its CHF 5.00 cannot be compared to the other subtotals.
- A cold receipt uses one SQL statement, with offers grouped by line. A separate cache holds up to 256 receipts for 30 seconds by default. List writes invalidate it immediately in this process. Changes from other processes can take until expiry to appear. Reopen a list to fetch another snapshot. The original `/optimize` remains the smaller response for just the cheapest allocation.
