package server

import (
	"database/sql"
	"net/http/httptest"
	"testing"
)

func TestHealthEndpointAndRouterWiring(t *testing.T) {
	opts := DefaultOptions()
	opts.EnableLogger = false
	app := New((*sql.DB)(nil), opts)

	resp, err := app.Test(httptest.NewRequest("GET", "/health", nil))
	if err != nil {
		t.Fatalf("health request failed: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("expected 200 from /health, got %d", resp.StatusCode)
	}
}
