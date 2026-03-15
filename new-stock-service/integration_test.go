//go:build integration

package main

// Integration tests for new-stock-service
//
// Prerequisites: docker compose up (all services must be running, including new-stock-service)
//
// Run:
//   go test -v -tags integration -timeout 60s ./new-stock-service/
//

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
)

const (
	testPostgresURL    = "postgres://postgres:postgres@localhost:5432/inventory?sslmode=disable"
	testRedisAddr      = "localhost:6379"
	testServiceURL     = "http://localhost:8083"
	testPollInterval   = 200 * time.Millisecond
	testProcessTimeout = 10 * time.Second
)

// infraClients holds live connections for a single test.
type infraClients struct {
	db  *pgxpool.Pool
	rdb *redis.Client
}

func connectInfra(t *testing.T) infraClients {
	t.Helper()
	ctx := context.Background()

	db, err := pgxpool.New(ctx, testPostgresURL)
	if err != nil {
		t.Fatalf("connect postgres: %v", err)
	}
	if err := db.Ping(ctx); err != nil {
		t.Fatalf("ping postgres: %v", err)
	}

	rdb := redis.NewClient(&redis.Options{Addr: testRedisAddr})
	if err := rdb.Ping(ctx).Err(); err != nil {
		t.Fatalf("ping redis: %v", err)
	}

	t.Cleanup(func() {
		rdb.Close()
		db.Close()
	})

	return infraClients{db: db, rdb: rdb}
}

// postStock sends a POST /stock request and returns the response.
func postStock(t *testing.T, items []stockItem) *http.Response {
	t.Helper()
	body, err := json.Marshal(addStockRequest{Items: items})
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	resp, err := http.Post(testServiceURL+"/stock", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("POST /stock: %v", err)
	}
	return resp
}

// stockQty returns the current DB quantity for a SKU (0 if not found).
func stockQty(t *testing.T, db *pgxpool.Pool, sku string) int {
	t.Helper()
	var qty int
	_ = db.QueryRow(context.Background(),
		"SELECT quantity FROM stock WHERE sku = $1", sku,
	).Scan(&qty)
	return qty
}

// TestGoldenPath_StockIncremented adds stock for an existing SKU and verifies
// the DB quantity is incremented and the response reports the update.
func TestGoldenPath_StockIncremented(t *testing.T) {
	infra := connectInfra(t)
	ctx := context.Background()

	const sku = "SKU-001" // Skittles, 500 units
	const addQty = 50

	// Clear any OOS cache entry so we can verify deletion later.
	infra.rdb.Del(ctx, "stock:"+sku)

	initialQty := stockQty(t, infra.db, sku)
	t.Cleanup(func() {
		infra.db.Exec(ctx, "UPDATE stock SET quantity = $1 WHERE sku = $2", initialQty, sku)
	})

	resp := postStock(t, []stockItem{
		{SKU: sku, Name: "Skittles", Quantity: addQty, UnitPrice: 2.99},
	})
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("want 200, got %d", resp.StatusCode)
	}

	var result addStockResponse
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		t.Fatalf("decode response: %v", err)
	}

	if result.Updated != 1 {
		t.Errorf("want Updated=1, got %d", result.Updated)
	}

	// DB quantity should have increased.
	if got := stockQty(t, infra.db, sku); got != initialQty+addQty {
		t.Errorf("stock quantity: want %d, got %d", initialQty+addQty, got)
	}
}

// TestCacheInvalidation_OOSKeyDeleted pre-seeds a stock:<sku>="0" Redis entry
// to simulate an OOS-cached SKU, then adds stock and verifies the key is deleted.
func TestCacheInvalidation_OOSKeyDeleted(t *testing.T) {
	infra := connectInfra(t)
	ctx := context.Background()

	const sku = "SKU-002" // Gummy Worms
	const addQty = 10

	// Pre-seed OOS entry.
	if err := infra.rdb.Set(ctx, "stock:"+sku, "0", 0).Err(); err != nil {
		t.Fatalf("seed Redis OOS key: %v", err)
	}

	initialQty := stockQty(t, infra.db, sku)
	t.Cleanup(func() {
		infra.rdb.Del(ctx, "stock:"+sku)
		infra.db.Exec(ctx, "UPDATE stock SET quantity = $1 WHERE sku = $2", initialQty, sku)
	})

	resp := postStock(t, []stockItem{
		{SKU: sku, Name: "Gummy Worms", Quantity: addQty, UnitPrice: 3.49},
	})
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("want 200, got %d", resp.StatusCode)
	}

	var result addStockResponse
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		t.Fatalf("decode response: %v", err)
	}

	// The SKU should appear in cache_invalidated.
	found := false
	for _, s := range result.CacheInvalidated {
		if s == sku {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("want %s in cache_invalidated, got %v", sku, result.CacheInvalidated)
	}

	// Redis key should be gone.
	_, err := infra.rdb.Get(ctx, "stock:"+sku).Result()
	if err != redis.Nil {
		t.Errorf("Redis key stock:%s should be deleted after restock, got err=%v", sku, err)
	}
}

// TestNoCache_NoError verifies that adding stock when no Redis OOS entry exists
// succeeds and does not report a cache invalidation for that SKU.
func TestNoCache_NoError(t *testing.T) {
	infra := connectInfra(t)
	ctx := context.Background()

	const sku = "SKU-003" // Chicken
	const addQty = 5

	// Ensure no cache key present.
	infra.rdb.Del(ctx, "stock:"+sku)

	initialQty := stockQty(t, infra.db, sku)
	t.Cleanup(func() {
		infra.db.Exec(ctx, "UPDATE stock SET quantity = $1 WHERE sku = $2", initialQty, sku)
	})

	resp := postStock(t, []stockItem{
		{SKU: sku, Name: "Chicken", Quantity: addQty, UnitPrice: 8.99},
	})
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("want 200, got %d", resp.StatusCode)
	}

	var result addStockResponse
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		t.Fatalf("decode response: %v", err)
	}

	if result.Updated != 1 {
		t.Errorf("want Updated=1, got %d", result.Updated)
	}

	// No cache entry was present, so nothing should be in cache_invalidated.
	for _, s := range result.CacheInvalidated {
		if s == sku {
			t.Errorf("unexpected cache_invalidated entry for %s (no key was set)", sku)
		}
	}

	// DB quantity should have increased.
	if got := stockQty(t, infra.db, sku); got != initialQty+addQty {
		t.Errorf("stock quantity: want %d, got %d", initialQty+addQty, got)
	}
}

// TestNewSKU_Inserted adds stock for a brand-new SKU (not in sample data)
// and verifies it is inserted into the DB, then cleans it up.
func TestNewSKU_Inserted(t *testing.T) {
	infra := connectInfra(t)
	ctx := context.Background()

	sku := fmt.Sprintf("SKU-TEST-%d", time.Now().UnixNano())
	const addQty = 20

	infra.rdb.Del(ctx, "stock:"+sku)
	t.Cleanup(func() {
		infra.rdb.Del(ctx, "stock:"+sku)
		infra.db.Exec(ctx, "DELETE FROM stock WHERE sku = $1", sku)
	})

	resp := postStock(t, []stockItem{
		{SKU: sku, Name: "Test Item", Quantity: addQty, UnitPrice: 1.00},
	})
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("want 200, got %d", resp.StatusCode)
	}

	if got := stockQty(t, infra.db, sku); got != addQty {
		t.Errorf("new SKU quantity: want %d, got %d", addQty, got)
	}
}

// TestValidation_EmptyItems verifies that a request with no items returns 400.
func TestValidation_EmptyItems(t *testing.T) {
	resp := postStock(t, []stockItem{})
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("want 400, got %d", resp.StatusCode)
	}
}

// TestValidation_ZeroQuantity verifies that an item with quantity=0 returns 400.
func TestValidation_ZeroQuantity(t *testing.T) {
	resp := postStock(t, []stockItem{
		{SKU: "SKU-001", Name: "Skittles", Quantity: 0, UnitPrice: 2.99},
	})
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("want 400, got %d", resp.StatusCode)
	}
}
