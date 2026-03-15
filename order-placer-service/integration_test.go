//go:build integration

package main

// Integration tests for order-placer-service
//
// Prerequisites: docker compose up (all services must be running, including order-placer-service)
//
// Run:
//   go test -v -tags integration -timeout 60s ./order-placer-service/
//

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
	testDLQ            = "order.dlq"
	testResultQueue    = "order-result-notification.queue"
	testProcessTimeout = 10 * time.Second
	testPollInterval   = 200 * time.Millisecond
)

// infraClients holds live connections for a single test.
type infraClients struct {
	db   *pgxpool.Pool
	rdb  *redis.Client
	ch   *amqp.Channel
	conn *amqp.Connection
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

// drainQueue discards all messages currently in a queue.
func drainQueue(t *testing.T, ch *amqp.Channel, queue string) {
	t.Helper()
	for {
		_, ok, err := ch.Get(queue, true)
		if err != nil || !ok {
			return
		}
	}
}

// waitForMessageInQueue polls queue using ch.Get until a message with the
// given MessageId is found or the timeout elapses.
func waitForMessageInQueue(t *testing.T, ch *amqp.Channel, queue, messageID string, timeout time.Duration) bool {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		msg, ok, err := ch.Get(queue, true)
		if err != nil {
			time.Sleep(testPollInterval)
			continue
		}
		if ok && msg.MessageId == messageID {
			return true
		}
		time.Sleep(testPollInterval)
	}
	return false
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

// TestGoldenPath publishes a valid order for a SKU with available stock.
// order-placer-service should call try_place_order successfully
// and insert the order into the DB.
func TestGoldenPath_OrderPlacedSuccessfully(t *testing.T) {
	infra := connectInfra(t)
	ctx := context.Background()

	const sku = "SKU-002" // Gummy Worms, 300 units
	orderID := fmt.Sprintf("test-placer-golden-%d", time.Now().UnixNano())

	// ensure cache does not include this entry
	infra.rdb.Del(ctx, "stock:"+sku)
	drainQueue(t, infra.ch, testResultQueue)

	initialQty := stockQty(t, infra.db, sku)
	t.Cleanup(func() { cleanupOrder(t, infra.db, orderID, sku, 1) })

	publish(t, infra.ch, queuedOrderMessage{
		ID:         orderID,
		CustomerID: "1",
		Items:      []orderItem{{SKU: sku, Quantity: 1}},
	})

	// order appears in DB.
	waitFor(t, testProcessTimeout, "order inserted into DB", func() bool {
		return orderExists(t, infra.db, orderID)
	})

	// stock was decremented by 1.
	if got := stockQty(t, infra.db, sku); got != initialQty-1 {
		t.Errorf("stock quantity: want %d, got %d", initialQty-1, got)
	}

	// result notification published.
	if !waitForMessageInQueue(t, infra.ch, testResultQueue, orderID, testProcessTimeout) {
		t.Error("order result was not published to result queue")
	}
}

// TestFailure_NotEnoughStock publishes an order requesting far more stock than
// is available (9999 vs 150). try_place_order returns success=false, and the Redis store is unchanged.
func TestFailure_NotEnoughStock(t *testing.T) {
	infra := connectInfra(t)
	ctx := context.Background()

	const sku = "SKU-003" // Chicken, 150 units — order 9999 to guarantee OOS
	orderID := fmt.Sprintf("test-placer-oos-%d", time.Now().UnixNano())

	// ensure cache does not include this entry
	infra.rdb.Del(ctx, "stock:"+sku)
	drainQueue(t, infra.ch, testDLQ)

	t.Cleanup(func() {
		infra.rdb.Del(ctx, "stock:"+sku)
		cleanupOrder(t, infra.db, orderID, "", 0) // no stock to restore — none was deducted
	})

	publish(t, infra.ch, queuedOrderMessage{
		ID:         orderID,
		CustomerID: "1",
		Items:      []orderItem{{SKU: sku, Quantity: 9999}},
	})

	time.Sleep(3 * time.Second)

	// Redis key is not present
	_, err := infra.rdb.Get(ctx, "stock:"+sku).Result()
	if err != redis.Nil {
		t.Errorf("Redis key stock:%s should be absent (stock not depleted), got err=%v", sku, err)
	}

	// no order row was inserted
	if orderExists(t, infra.db, orderID) {
		t.Error("order should not exist in DB when try_place_order returns OOS")
	}

	// stock quantity is unchanged
	if got := stockQty(t, infra.db, sku); got != 150 {
		t.Errorf("stock quantity should be unchanged at 150, got %d", got)
	}

	// message landed on DLQ.
	if !waitForMessageInQueue(t, infra.ch, testDLQ, orderID, testProcessTimeout) {
		t.Error("failed order was not routed to DLQ")
	}
}

// TestFail_CachedOOS_SkipsDB pre-seeds the Redis key for a SKU to "0"
// and publishes an order for that SKU. The service should short-circuit before
// calling try_place_order. After, there is no order in the DB and the Redis
// key should remain in-place.
func TestFail_CachedOOS_SkipsDB(t *testing.T) {
	infra := connectInfra(t)
	ctx := context.Background()

	const sku = "SKU-001" // Skittles
	orderID := fmt.Sprintf("test-placer-fastfail-%d", time.Now().UnixNano())

	initialQty := stockQty(t, infra.db, sku)

	// pre-seed cache to simulate stock already previously marked as OOS
	if err := infra.rdb.Set(ctx, "stock:"+sku, "0", 0).Err(); err != nil {
		t.Fatalf("failed to seed Redis OOS key: %v", err)
	}
	drainQueue(t, infra.ch, testDLQ)

	t.Cleanup(func() {
		infra.rdb.Del(ctx, "stock:"+sku)
		cleanupOrder(t, infra.db, orderID, "", 0)
	})

	publish(t, infra.ch, queuedOrderMessage{
		ID:         orderID,
		CustomerID: "1",
		Items:      []orderItem{{SKU: sku, Quantity: 1}},
	})

	// service processing time
	time.Sleep(3 * time.Second)

	// no order was inserted
	if orderExists(t, infra.db, orderID) {
		t.Error("order should not exist in DB when fast-fail triggers")
	}

	// stock quantity is unchanged (DB was never reached)
	if got := stockQty(t, infra.db, sku); got != initialQty {
		t.Errorf("stock should be unchanged at %d, got %d", initialQty, got)
	}

	// Redis key is still "0" and present
	val, err := infra.rdb.Get(ctx, "stock:"+sku).Result()
	if err != nil || val != "0" {
		t.Errorf("Redis key stock:%s should still be '0' after fast-fail, got val=%q err=%v", sku, val, err)
	}

	// message landed on DLQ.
	if !waitForMessageInQueue(t, infra.ch, testDLQ, orderID, testProcessTimeout) {
		t.Error("fast-failed order was not routed to DLQ")
	}
}

// TestFail_ZeroStock_MarksRedis verifies that when a SKU's stock is
// 0 in the DB, markZeroStockIfDepleted sets the Redis key to "0"
// so future orders fast-fail without hitting the DB.
func TestFail_ZeroStock_MarksRedis(t *testing.T) {
	infra := connectInfra(t)
	ctx := context.Background()

	const sku = "SKU-004" // Rice
	orderID := fmt.Sprintf("test-placer-depleted-%d", time.Now().UnixNano())

	// Save initial quantity for cleanup
	initialQty := stockQty(t, infra.db, sku)

	// Set stock to 0 directly so the stored proc sees truly depleted inventory.
	if _, err := infra.db.Exec(ctx, "UPDATE stock SET quantity = 0 WHERE sku = $1", sku); err != nil {
		t.Fatalf("failed to zero out stock for %s: %v", sku, err)
	}

	// ensure Redis cache is empty
	infra.rdb.Del(ctx, "stock:"+sku)
	drainQueue(t, infra.ch, testDLQ)

	t.Cleanup(func() {
		infra.rdb.Del(ctx, "stock:"+sku)
		infra.db.Exec(ctx, "UPDATE stock SET quantity = $1 WHERE sku = $2", initialQty, sku)
		cleanupOrder(t, infra.db, orderID, "", 0)
	})

	publish(t, infra.ch, queuedOrderMessage{
		ID:         orderID,
		CustomerID: "1",
		Items:      []orderItem{{SKU: sku, Quantity: 1}},
	})

	// Redis key is set to "0" because stock is truly depleted.
	waitFor(t, testProcessTimeout, "Redis OOS key set to 0 for depleted SKU", func() bool {
		val, err := infra.rdb.Get(ctx, "stock:"+sku).Result()
		return err == nil && val == "0"
	})

	// no order row was inserted
	if orderExists(t, infra.db, orderID) {
		t.Error("order should not exist in DB when stock is zero")
	}

	// message landed on DLQ
	if !waitForMessageInQueue(t, infra.ch, testDLQ, orderID, testProcessTimeout) {
		t.Error("depleted-stock order was not routed to DLQ")
	}
}
