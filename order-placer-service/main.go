package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/redis/go-redis/v9"
)

const (
	defaultPort            = "8084"
	defaultLogPath         = "/logs/order-placer-service.log"
	defaultConsumerCount   = 3
	defaultPrefetchCount   = 1
	defaultShutdownTimeout = 15 * time.Second
)

type config struct {
	port             string
	logPath          string
	rabbitURL        string
	exchange         string
	orderQueue       string
	dlqRoutingKey    string
	resultQueue      string
	resultRoutingKey string
	consumerCount    int
	prefetchCount    int
	postgresURL      string
	redisAddr        string
	shutdownTimeout  time.Duration
}

type orderResultMessage struct {
	ID         string      `json:"id"`
	CustomerID string      `json:"customer_id"`
	Status     string      `json:"status"`
	Items      []orderItem `json:"items"`
}

type orderItem struct {
	SKU      string `json:"sku"`
	Quantity int    `json:"quantity"`
}

type queuedOrderMessage struct {
	ID         string      `json:"id"`
	CustomerID string      `json:"customer_id"`
	Items      []orderItem `json:"items"`
}

type metrics struct {
	ordersProcessed  prometheus.Counter
	ordersSucceeded  prometheus.Counter
	ordersFailed     *prometheus.CounterVec
	redisCacheHits   prometheus.Counter
	redisCacheMisses prometheus.Counter
}

type app struct {
	cfg       config
	logger    *log.Logger
	db        *pgxpool.Pool
	redis     *redis.Client
	metrics   metrics
	publishCh *amqp.Channel
}

func main() {
	cfg := loadConfig()
	logger, err := newLogger(cfg.logPath)
	if err != nil {
		panic(err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	db, err := pgxpool.New(ctx, cfg.postgresURL)
	if err != nil {
		logger.Fatalf("failed to connect to postgres: %v", err)
	}
	defer db.Close()

	rdb := redis.NewClient(&redis.Options{Addr: cfg.redisAddr})
	defer rdb.Close()

	conn, err := amqp.Dial(cfg.rabbitURL)
	if err != nil {
		logger.Fatalf("failed to connect to rabbitmq: %v", err)
	}
	defer conn.Close()

	a := newApp(cfg, logger, db, rdb)

	publishCh, err := conn.Channel()
	if err != nil {
		logger.Fatalf("failed to open publish channel: %v", err)
	}
	defer publishCh.Close()
	a.publishCh = publishCh

	var wg sync.WaitGroup
	for i := range cfg.consumerCount {
		ch, chErr := conn.Channel()
		if chErr != nil {
			logger.Fatalf("failed to open amqp channel %d: %v", i, chErr)
		}
		if qosErr := ch.Qos(cfg.prefetchCount, 0, false); qosErr != nil {
			logger.Fatalf("failed to set qos on channel %d: %v", i, qosErr)
		}
		deliveries, conErr := ch.Consume(cfg.orderQueue, fmt.Sprintf("order-placer-%d", i), false, false, false, false, nil)
		if conErr != nil {
			logger.Fatalf("failed to start consumer %d: %v", i, conErr)
		}
		wg.Add(1)
		go func(deliveries <-chan amqp.Delivery, ch *amqp.Channel) {
			defer wg.Done()
			defer ch.Close()
			a.runConsumer(ctx, deliveries)
		}(deliveries, ch)
	}

	server := &http.Server{
		Addr:              ":" + cfg.port,
		Handler:           a.routes(),
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() {
		logger.Printf("order-placer-service listening on %s", server.Addr)
		if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Fatalf("http server failed: %v", err)
		}
	}()

	<-ctx.Done()
	logger.Println("shutdown signal received, waiting for in-flight messages")

	shutdownCtx, cancel := context.WithTimeout(context.Background(), cfg.shutdownTimeout)
	defer cancel()
	_ = server.Shutdown(shutdownCtx)
	wg.Wait()
	logger.Println("order-placer-service shut down cleanly")
}

func loadConfig() config {
	consumerCount, _ := strconv.Atoi(envOrDefault("CONSUMER_COUNT", strconv.Itoa(defaultConsumerCount)))
	prefetchCount, _ := strconv.Atoi(envOrDefault("PREFETCH_COUNT", strconv.Itoa(defaultPrefetchCount)))
	if consumerCount <= 0 {
		consumerCount = defaultConsumerCount
	}
	if prefetchCount <= 0 {
		prefetchCount = defaultPrefetchCount
	}
	return config{
		port:             envOrDefault("PORT", defaultPort),
		logPath:          envOrDefault("LOG_PATH", defaultLogPath),
		rabbitURL:        envOrDefault("RABBITMQ_URL", "amqp://guest:guest@rabbitmq:5672/"),
		exchange:         envOrDefault("RABBITMQ_EXCHANGE", "orders.direct"),
		orderQueue:       envOrDefault("ORDER_QUEUE_NAME", "order.queue"),
		dlqRoutingKey:    envOrDefault("ORDER_DLQ_ROUTING_KEY", "order.failed"),
		resultQueue:      envOrDefault("ORDER_RESULT_QUEUE_NAME", "order-result-notification.queue"),
		resultRoutingKey: envOrDefault("ORDER_RESULT_ROUTING_KEY", "order.result"),
		consumerCount:    consumerCount,
		prefetchCount:    prefetchCount,
		postgresURL:      envOrDefault("POSTGRES_URL", "postgres://postgres:postgres@inventory-postgres:5432/inventory"),
		redisAddr:        envOrDefault("REDIS_ADDR", "inventory-redis:6379"),
		shutdownTimeout:  defaultShutdownTimeout,
	}
}

func newApp(cfg config, logger *log.Logger, db *pgxpool.Pool, rdb *redis.Client) *app {
	ordersProcessed := prometheus.NewCounter(prometheus.CounterOpts{
		Name: "order_placer_service_orders_processed_total",
		Help: "Total number of orders consumed from the queue.",
	})
	ordersSucceeded := prometheus.NewCounter(prometheus.CounterOpts{
		Name: "order_placer_service_orders_succeeded_total",
		Help: "Total number of orders placed successfully.",
	})
	ordersFailed := prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "order_placer_service_orders_failed_total",
		Help: "Total number of failed orders.",
	}, []string{"reason"})
	redisCacheHits := prometheus.NewCounter(prometheus.CounterOpts{
		Name: "order_placer_service_redis_cache_hits_total",
		Help: "Total number of Redis stock cache hits.",
	})
	redisCacheMisses := prometheus.NewCounter(prometheus.CounterOpts{
		Name: "order_placer_service_redis_cache_misses_total",
		Help: "Total number of Redis stock cache misses.",
	})

	prometheus.MustRegister(ordersProcessed, ordersSucceeded, ordersFailed, redisCacheHits, redisCacheMisses)

	return &app{
		cfg:    cfg,
		logger: logger,
		db:     db,
		redis:  rdb,
		metrics: metrics{
			ordersProcessed:  ordersProcessed,
			ordersSucceeded:  ordersSucceeded,
			ordersFailed:     ordersFailed,
			redisCacheHits:   redisCacheHits,
			redisCacheMisses: redisCacheMisses,
		},
	}
}

func (a *app) routes() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/metrics", promhttp.Handler())
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	return mux
}

func (a *app) runConsumer(ctx context.Context, deliveries <-chan amqp.Delivery) {
	for {
		select {
		case <-ctx.Done():
			return
		case d, ok := <-deliveries:
			if !ok {
				return
			}
			a.processDelivery(ctx, d)
		}
	}
}

func (a *app) processDelivery(ctx context.Context, d amqp.Delivery) {
	a.metrics.ordersProcessed.Inc()

	var msg queuedOrderMessage
	if err := json.Unmarshal(d.Body, &msg); err != nil {
		a.logger.Printf("bad message body, sending to DLQ: %v", err)
		a.metrics.ordersFailed.WithLabelValues("invalid").Inc()
		_ = d.Nack(false, false)
		return
	}

	customerID, err := strconv.Atoi(msg.CustomerID)
	if err != nil {
		a.logger.Printf("invalid customer_id %q, sending to DLQ: %v", msg.CustomerID, err)
		a.metrics.ordersFailed.WithLabelValues("invalid").Inc()
		_ = d.Nack(false, false)
		return
	}

	if oos := a.shortCircuitCachedEmptyInventoryItems(ctx, msg.Items); oos != "" {
		a.logger.Printf("order %s fast-failed: sku %s is OOS in cache", msg.ID, oos)
		a.metrics.ordersFailed.WithLabelValues("oos").Inc()
		_ = d.Nack(false, false)
		return
	}

	success, oosSKUs, err := a.tryPlaceOrder(ctx, msg.ID, customerID, msg.Items)
	if err != nil {
		a.logger.Printf("transient DB error for order %s, requeueing: %v", msg.ID, err)
		a.metrics.ordersFailed.WithLabelValues("error").Inc()
		_ = d.Nack(false, true)
		return
	}

	if !success {
		a.logger.Printf("order %s OOS for skus: %v, sending to DLQ", msg.ID, oosSKUs)
		a.markZeroStockIfDepleted(ctx, oosSKUs)
		a.metrics.ordersFailed.WithLabelValues("oos").Inc()
		_ = d.Nack(false, false)
		return
	}

	a.publishOrderResult(ctx, msg)
	a.invalidateStockCache(ctx, msg.Items)
	a.metrics.ordersSucceeded.Inc()
	a.logger.Printf("order placed successfully: id=%s customer=%d items=%d", msg.ID, customerID, len(msg.Items))
	_ = d.Ack(false)
}

func (a *app) shortCircuitCachedEmptyInventoryItems(ctx context.Context, items []orderItem) string {
	for _, item := range items {
		key := "stock:" + item.SKU
		val, err := a.redis.Get(ctx, key).Result()
		if err == redis.Nil {
			a.metrics.redisCacheMisses.Inc()
			continue
		}
		if err != nil {
			a.logger.Printf("redis GET %s error (degrading gracefully): %v", key, err)
			continue
		}
		a.metrics.redisCacheHits.Inc()
		if val == "0" {
			return item.SKU
		}
	}
	return ""
}

func (a *app) tryPlaceOrder(ctx context.Context, orderID string, customerID int, items []orderItem) (bool, []string, error) {
	// parameterized query: SELECT success, oos_skus FROM try_place_order($1, $2, ARRAY[ROW($3::text,$4::int),...]::order_item_input[])
	args := []any{orderID, customerID}
	rowParts := make([]string, 0, len(items))
	for _, item := range items {
		skuIdx := len(args) + 1
		qtyIdx := len(args) + 2
		args = append(args, item.SKU, item.Quantity)
		rowParts = append(rowParts, fmt.Sprintf("ROW($%d::text,$%d::int)", skuIdx, qtyIdx))
	}
	query := fmt.Sprintf(
		"SELECT success, oos_skus FROM try_place_order($1, $2, ARRAY[%s]::order_item_input[])",
		strings.Join(rowParts, ","),
	)

	var success bool
	var oosSKUs []string
	err := a.db.QueryRow(ctx, query, args...).Scan(&success, &oosSKUs)
	if err != nil {
		return false, nil, err
	}
	return success, oosSKUs, nil
}

func (a *app) markZeroStockIfDepleted(ctx context.Context, skus []string) {
	for _, sku := range skus {
		var qty int
		err := a.db.QueryRow(ctx, "SELECT quantity FROM stock WHERE sku = $1", sku).Scan(&qty)
		if err != nil {
			a.logger.Printf("failed to check stock quantity for %s: %v", sku, err)
			continue
		}
		if qty == 0 {
			if err := a.redis.Set(ctx, "stock:"+sku, "0", 0).Err(); err != nil {
				a.logger.Printf("failed to mark zero stock for %s: %v", sku, err)
			}
		}
	}
}

func (a *app) publishOrderResult(ctx context.Context, msg queuedOrderMessage) {
	result := orderResultMessage{
		ID:         msg.ID,
		CustomerID: msg.CustomerID,
		Status:     "SUCCESS",
		Items:      msg.Items,
	}
	body, err := json.Marshal(result)
	if err != nil {
		a.logger.Printf("failed to marshal order result for %s: %v", msg.ID, err)
		return
	}
	err = a.publishCh.PublishWithContext(ctx,
		a.cfg.exchange, a.cfg.resultRoutingKey, false, false,
		amqp.Publishing{
			ContentType:  "application/json",
			Body:         body,
			DeliveryMode: amqp.Persistent,
			MessageId:    msg.ID,
		},
	)
	if err != nil {
		a.logger.Printf("failed to publish order result for %s: %v", msg.ID, err)
	}
}

func (a *app) invalidateStockCache(ctx context.Context, items []orderItem) {
	keys := make([]string, len(items))
	for i, item := range items {
		keys[i] = "stock:" + item.SKU
	}
	if err := a.redis.Del(ctx, keys...).Err(); err != nil {
		a.logger.Printf("failed to invalidate stock cache for %v: %v", keys, err)
	}
}

func newLogger(logPath string) (*log.Logger, error) {
	if err := os.MkdirAll(filepath.Dir(logPath), os.ModePerm); err != nil {
		return nil, err
	}
	file, err := os.OpenFile(logPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o666)
	if err != nil {
		return nil, err
	}
	return log.New(file, "order-placer-service ", log.LstdFlags|log.LUTC), nil
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func envOrDefault(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
