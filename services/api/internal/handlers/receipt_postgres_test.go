package handlers_test

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"reflect"
	"testing"

	"github.com/LLRHook/swiss-grocery/services/api/internal/server"
)

// TestPostgresReceipt runs the bundled mobile example through the real router,
// SQL, migration defaults and numeric rounding in an isolated scratch schema.
func TestPostgresReceipt(t *testing.T) {
	db, _ := openIsolatedPostgresSchema(t)
	_, err := db.Exec(`
		INSERT INTO stores(id,name,slug) VALUES (101,'Birch','birch'),(102,'Cedar','cedar'),(103,'Pine','pine');
		INSERT INTO products(id,name,unit) VALUES (1,'Pears','kg'),(2,'Oats','piece'),(3,'Flour','piece');
		INSERT INTO products(id,name,unit,unit_quantity) VALUES (4,'Flour 500 g','g',500),(5,'Milk','liter',0.5),(6,'Eggs','piece',6);
		INSERT INTO shopping_lists(id,name) VALUES (1,'Saturday market'),(2,'Empty'),(3,'Recipe');
		INSERT INTO shopping_list_items(list_id,product_id,name,quantity,unit,checked) VALUES
			(1,1,'Pears',0.5,'kg',false),(1,2,'Oats',2,'pack',false),
			(1,1,'Pears',1.25,'kg',false),(1,3,'Flour',1,'bag',false),
			(1,NULL,'Flowers',1,NULL,false),(1,1,'Bought',1,NULL,true);
		INSERT INTO shopping_list_items(list_id,product_id,name,quantity,unit) VALUES
			(3,4,'Flour',600,'g'),(3,5,'Milk',750,'ml'),(3,6,'Eggs',7,'piece'),(3,4,'More flour',2,'tbsp');
		INSERT INTO store_products(product_id,store_id,current_price) VALUES (4,101,1.35),(4,102,1.60),(5,101,0.95),(6,101,3.20);
		INSERT INTO store_products(product_id,store_id,current_price,last_scraped_at) VALUES
			(1,101,1.15,'2025-04-12 10:30+02'),(2,101,2.70,'2025-04-12 08:30Z'),(2,103,2.50,'2025-04-12 08:30Z');
		INSERT INTO store_products(product_id,store_id,current_price,currency,in_stock) VALUES
			(1,102,2.01,'CHF',true),(2,102,2.40,'CHF',true),
			(1,103,0.10,'EUR',true),(3,101,1,'CHF',false);`)
	if err != nil {
		t.Fatal(err)
	}
	opts := server.DefaultOptions()
	opts.EnableLogger = false
	app := server.New(db, opts)
	get := func(path string, status int) map[string]any {
		t.Helper()
		res, err := app.Test(httptest.NewRequest("GET", "/api/v1/lists/"+path, nil))
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		if res.StatusCode != status {
			t.Fatalf("%s status %d want %d", path, res.StatusCode, status)
		}
		var data map[string]any
		if err := json.NewDecoder(res.Body).Decode(&data); err != nil {
			t.Fatal(err)
		}
		return data
	}
	demo, err := os.ReadFile("../../../../apps/mobile/demo.json")
	if err != nil {
		t.Fatal(err)
	}
	var want map[string]any
	if err := json.Unmarshal(demo, &want); err != nil {
		t.Fatal(err)
	}
	if got := get("1/receipt", 200); !reflect.DeepEqual(got, want) {
		t.Fatalf("receipt differs from mobile demo: %+v", got)
	}
	if plan := get("1/optimize", 200); plan["total_cost"] != 6.82 || plan["unpriced_linked_items"] != float64(1) {
		t.Fatalf("optimizer disagrees: %+v", plan)
	}
	if empty := get("2/receipt", 200); empty["subtotal_cents"] != nil || len(empty["lines"].([]any)) != 0 {
		t.Fatalf("empty: %+v", empty)
	}
	// 2 x 1.35 + 2 x 0.95 + 2 x 3.20 = 11.00; tablespoons of flour stay unpriced.
	if recipe := get("3/receipt", 200); recipe["subtotal_cents"] != float64(1100) || recipe["priced"] != float64(3) {
		t.Fatalf("recipe amounts: %+v", recipe)
	}
	if plan := get("3/optimize", 200); plan["total_cost"] != float64(11) || plan["unit_mismatch_items"] != float64(1) || plan["savings"] != 0.5 {
		t.Fatalf("recipe plan: %+v", plan)
	}
	get("4/receipt", 404)
}
