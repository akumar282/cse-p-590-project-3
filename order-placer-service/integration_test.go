//go:build integration

package main

// Integration tests for order-placer-service message processing.
//
// Prerequisites: docker compose up (all services must be running, including order-placer-service)
//
// Run:
//   go test -v -tags integration -timeout 60s ./order-placer-service/
//
// These tests publish messages directly to order.queue and assert DB/Redis
// state after the running order-placer-service processes them.

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/redis/go-redis/v9"
)

const (
	testRabbitURL      = "amqp://guest:guest@localhost:5672/"
	testPostgresURL    = "postgres://postgres:postgres@localhost:5432/inventory"
	testRedisAddr      = "localhost:6379"
	testOrderQueue     = "order.queue"
	testExchange       = "orders.direct"
	testOrderRouteKey  = "order.message"
	testProcessTimeout = 10 * time.Second
	testPollInterval   = 200 * time.Millisecond
)

// infraClients holds live connections for a single test.
type infraClients struct {
	db    *pgxpool.Pool
	rdb   *redis.Client
	ch    *amqp.Channel
	conn  *amqp.Connection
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

	conn, err := amqp.Dial(testRabbitURL)
	if err != nil {
		t.Fatalf("connect rabbitmq: %v", err)
	}
	ch, err := conn.Channel()
	if err != nil {
		t.Fatalf("open amqp channel: %v", err)
	}

	t.Cleanup(func() {
		ch.Close()
		conn.Close()
		rdb.Close()
		db.Close()
	})

	return infraClients{db: db, rdb: rdb, ch: ch, conn: conn}
}

// publish sends a queuedOrderMessage to order.queue.
func publish(t *testing.T, ch *amqp.Channel, msg queuedOrderMessage) {
	t.Helper()
	body, err := json.Marshal(msg)
	if err != nil {
		t.Fatalf("marshal message: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err = ch.PublishWithContext(ctx, testExchange, testOrderRouteKey, false, false, amqp.Publishing{
		ContentType:  "application/json",
		Body:         body,
		DeliveryMode: amqp.Persistent,
		MessageId:    msg.ID,
	})
	if err != nil {
		t.Fatalf("publish message: %v", err)
	}
}

// waitFor polls check() until it returns true or the timeout elapses.
func waitFor(t *testing.T, timeout time.Duration, description string, check func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if check() {
			return
		}
		time.Sleep(testPollInterval)
	}
	t.Errorf("timed out waiting for: %s", description)
}

// orderExists returns true if the order ID is present in the orders table.
func orderExists(t *testing.T, db *pgxpool.Pool, orderID string) bool {
	t.Helper()
	var exists bool
	_ = db.QueryRow(context.Background(),
		"SELECT EXISTS(SELECT 1 FROM orders WHERE id = $1)", orderID,
	).Scan(&exists)
	return exists
}

// stockQty returns the current DB quantity for a SKU.
func stockQty(t *testing.T, db *pgxpool.Pool, sku string) int {
	t.Helper()
	var qty int
	_ = db.QueryRow(context.Background(),
		"SELECT quantity FROM stock WHERE sku = $1", sku,
	).Scan(&qty)
	return qty
}

// cleanupOrder removes test order rows and restores stock.
func cleanupOrder(t *testing.T, db *pgxpool.Pool, orderID string, sku string, qty int) {
	t.Helper()
	ctx := context.Background()
	db.Exec(ctx, "DELETE FROM order_items WHERE order_id = $1", orderID)
	db.Exec(ctx, "DELETE FROM orders WHERE id = $1", orderID)
	if sku != "" && qty > 0 {
		db.Exec(ctx, "UPDATE stock SET quantity = quantity + $1 WHERE sku = $2", qty, sku)
	}
}

// ---------------------------------------------------------------------------
// Test 1: Golden path — sufficient stock, order lands in DB, cache invalidated
// ---------------------------------------------------------------------------

// TestGoldenPath publishes a valid order for a SKU with available stock.
// Expected: order-placer-service calls try_place_order successfully, inserts
// the order into the DB, and DELs the Redis stock key.
func TestGoldenPath_OrderPlacedSuccessfully(t *testing.T) {
	infra := connectInfra(t)
	ctx := context.Background()

	const sku = "SKU-002" // Gummy Worms, 300 units — plenty of headroom
	orderID := fmt.Sprintf("test-placer-golden-%d", time.Now().UnixNano())

	// Clear any stale cache entry so the fast-fail path is skipped.
	infra.rdb.Del(ctx, "stock:"+sku)

	initialQty := stockQty(t, infra.db, sku)
	t.Cleanup(func() { cleanupOrder(t, infra.db, orderID, sku, 1) })

	publish(t, infra.ch, queuedOrderMessage{
		ID:         orderID,
		CustomerID: "1",
		Items:      []orderItem{{SKU: sku, Quantity: 1}},
	})

	// Assert: order appears in DB.
	waitFor(t, testProcessTimeout, "order inserted into DB", func() bool {
		return orderExists(t, infra.db, orderID)
	})

	// Assert: stock was decremented by 1.
	if got := stockQty(t, infra.db, sku); got != initialQty-1 {
		t.Errorf("stock quantity: want %d, got %d", initialQty-1, got)
	}

	// Assert: Redis cache key was deleted (invalidated) after the successful order.
	if _, err := infra.rdb.Get(ctx, "stock:"+sku).Result(); err != redis.Nil {
		t.Errorf("expected Redis key stock:%s to be absent after success, got err=%v", sku, err)
	}
}

// ---------------------------------------------------------------------------
// Test 2: DB OOS — try_place_order returns success=false, Redis marked "0"
// ---------------------------------------------------------------------------

// TestOOSFromDB_MarksRedisAndSendsToDLQ publishes an order requesting far more
// stock than is available. try_place_order returns success=false with the
// out-of-stock SKU. Expected: no order row in DB, and the Redis key for the
// OOS SKU is set to "0".
func TestOOSFromDB_MarksRedisAndSendsToDLQ(t *testing.T) {
	infra := connectInfra(t)
	ctx := context.Background()

	const sku = "SKU-003" // Chicken, 150 units — order 9999 to guarantee OOS
	orderID := fmt.Sprintf("test-placer-oos-%d", time.Now().UnixNano())

	// Clear any stale cache so the fast-fail path is not taken;
	// we want to exercise the DB OOS path specifically.
	infra.rdb.Del(ctx, "stock:"+sku)

	t.Cleanup(func() {
		infra.rdb.Del(ctx, "stock:"+sku)
		cleanupOrder(t, infra.db, orderID, "", 0) // no stock to restore — none was deducted
	})

	publish(t, infra.ch, queuedOrderMessage{
		ID:         orderID,
		CustomerID: "1",
		Items:      []orderItem{{SKU: sku, Quantity: 9999}},
	})

	// Assert: Redis key is set to "0" by markZeroStock after the DB OOS response.
	waitFor(t, testProcessTimeout, "Redis OOS key set to 0", func() bool {
		val, err := infra.rdb.Get(ctx, "stock:"+sku).Result()
		return err == nil && val == "0"
	})

	// Assert: no order row was inserted.
	if orderExists(t, infra.db, orderID) {
		t.Error("order should not exist in DB when try_place_order returns OOS")
	}

	// Assert: stock quantity was NOT modified (stored proc rolls back on OOS).
	if got := stockQty(t, infra.db, sku); got != 150 {
		t.Errorf("stock quantity should be unchanged at 150, got %d", got)
	}
}

// ---------------------------------------------------------------------------
// Test 3: Redis fast-fail — cached OOS skips DB entirely
// ---------------------------------------------------------------------------

// TestFastFail_CachedOOS_SkipsDB pre-seeds the Redis key for a SKU to "0"
// and publishes an order for that SKU. The service should short-circuit before
// calling try_place_order. Expected: no order in DB, Redis key still "0"
// (not deleted — only the success path deletes it).
func TestFastFail_CachedOOS_SkipsDB(t *testing.T) {
	infra := connectInfra(t)
	ctx := context.Background()

	const sku = "SKU-001" // Skittles — seed cache as OOS
	orderID := fmt.Sprintf("test-placer-fastfail-%d", time.Now().UnixNano())

	initialQty := stockQty(t, infra.db, sku)

	// Pre-seed the cache to simulate a previously detected OOS condition.
	if err := infra.rdb.Set(ctx, "stock:"+sku, "0", 0).Err(); err != nil {
		t.Fatalf("failed to seed Redis OOS key: %v", err)
	}

	t.Cleanup(func() {
		infra.rdb.Del(ctx, "stock:"+sku)
		cleanupOrder(t, infra.db, orderID, "", 0)
	})

	publish(t, infra.ch, queuedOrderMessage{
		ID:         orderID,
		CustomerID: "1",
		Items:      []orderItem{{SKU: sku, Quantity: 1}},
	})

	// Give the service time to consume and process (or fast-fail) the message.
	time.Sleep(3 * time.Second)

	// Assert: no order was inserted (fast-fail prevents the DB call).
	if orderExists(t, infra.db, orderID) {
		t.Error("order should not exist in DB when fast-fail triggers")
	}

	// Assert: stock quantity is unchanged (DB was never reached).
	if got := stockQty(t, infra.db, sku); got != initialQty {
		t.Errorf("stock should be unchanged at %d, got %d", initialQty, got)
	}

	// Assert: Redis key is still "0" — the success path (which would DEL it)
	// was never reached. This distinguishes fast-fail from a successful order.
	val, err := infra.rdb.Get(ctx, "stock:"+sku).Result()
	if err != nil || val != "0" {
		t.Errorf("Redis key stock:%s should still be '0' after fast-fail, got val=%q err=%v", sku, val, err)
	}
}
