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
		INSERT INTO products(id,name) VALUES (1,'Pears'),(2,'Oats'),(3,'Flour');
		INSERT INTO shopping_lists(id,name) VALUES (1,'Saturday market'),(2,'Empty');
		INSERT INTO shopping_list_items(list_id,product_id,name,quantity,unit,checked) VALUES
			(1,1,'Pears',0.5,'kg',false),(1,2,'Oats',2,'pack',false),
			(1,1,'Pears',1.25,'kg',false),(1,3,'Flour',1,'bag',false),
			(1,NULL,'Flowers',1,NULL,false),(1,1,'Bought',1,NULL,true);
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
	get("3/receipt", 404)
}
