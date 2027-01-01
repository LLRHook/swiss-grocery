package handlers

import (
	"net/http/httptest"
	"testing"
)

func runEndpointBench(b *testing.B, cat *synthCatalog, cacheEnabled bool, target string) {
	app, _, _, cleanup := newTestApp(cat, cacheEnabled)
	defer cleanup()

	if cacheEnabled {
		// Warm the cache once before timing steady-state warm hits.
		resp, err := app.Test(httptest.NewRequest("GET", target, nil))
		if err != nil || resp.StatusCode != 200 {
			b.Fatalf("warmup failed: %v %v", err, resp)
		}
		_ = resp.Body.Close()
	}

	cat.metrics.reset()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest("GET", target, nil)
		resp, err := app.Test(req)
		if err != nil || resp.StatusCode != 200 {
			b.Fatalf("unexpected error/status: %v %v", err, resp)
		}
		_ = resp.Body.Close()
	}
	b.StopTimer()
	b.ReportMetric(float64(cat.metrics.queriesExecuted.Load())/float64(b.N), "queries/op")
	b.ReportMetric(float64(cat.metrics.rowsReturned.Load())/float64(b.N), "rows/op")
}

func BenchmarkListOptimize50_Cold(b *testing.B) {
	runEndpointBench(b, newSyntheticCatalog(500, 50), false, "/api/v1/lists/1/optimize")
}

func BenchmarkListOptimize50_Warm(b *testing.B) {
	runEndpointBench(b, newSyntheticCatalog(500, 50), true, "/api/v1/lists/1/optimize")
}

func BenchmarkListOptimize150_Cold(b *testing.B) {
	runEndpointBench(b, newSyntheticCatalog(500, 150), false, "/api/v1/lists/1/optimize")
}

func BenchmarkListOptimize150_Warm(b *testing.B) {
	runEndpointBench(b, newSyntheticCatalog(500, 150), true, "/api/v1/lists/1/optimize")
}

func BenchmarkReceipt150_Cold(b *testing.B) {
	runEndpointBench(b, newSyntheticCatalog(500, 150), false, "/api/v1/lists/1/receipt")
}

func BenchmarkReceipt150_Warm(b *testing.B) {
	runEndpointBench(b, newSyntheticCatalog(500, 150), true, "/api/v1/lists/1/receipt")
}

func BenchmarkListGet50_Cold(b *testing.B) {
	runEndpointBench(b, newSyntheticCatalog(500, 50), false, "/api/v1/lists/1")
}

func BenchmarkListGet50_Warm(b *testing.B) {
	runEndpointBench(b, newSyntheticCatalog(500, 50), true, "/api/v1/lists/1")
}

func BenchmarkProductSearch_Cold(b *testing.B) {
	runEndpointBench(b, newSyntheticCatalog(500, 50), false, "/api/v1/products?q=Vollmilch&limit=20&offset=0")
}

func BenchmarkProductSearch_Warm(b *testing.B) {
	runEndpointBench(b, newSyntheticCatalog(500, 50), true, "/api/v1/products?q=Vollmilch&limit=20&offset=0")
}

func BenchmarkProductBarcode_Cold(b *testing.B) {
	runEndpointBench(b, newSyntheticCatalog(500, 50), false, "/api/v1/products/barcode/7610000000001")
}

func BenchmarkProductBarcode_Warm(b *testing.B) {
	runEndpointBench(b, newSyntheticCatalog(500, 50), true, "/api/v1/products/barcode/7610000000001")
}

func BenchmarkProductComparePrice_Cold(b *testing.B) {
	runEndpointBench(b, newSyntheticCatalog(500, 50), false, "/api/v1/products/1/prices")
}

func BenchmarkProductComparePrice_Warm(b *testing.B) {
	runEndpointBench(b, newSyntheticCatalog(500, 50), true, "/api/v1/products/1/prices")
}
