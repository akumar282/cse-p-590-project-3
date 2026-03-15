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
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/redis/go-redis/v9"
)

const (
	defaultPort    = "8083"
	defaultLogPath = "/logs/new-stock-service.log"

	// stockCacheKeyPrefix is the Redis key prefix used by the order-placer service
	// to cache stock levels. Format: "stock:<sku>", value "0" means out-of-stock.
	stockCacheKeyPrefix = "stock:"
)

type config struct {
	port            string
	logPath         string
	pgDSN           string
	redisAddr       string
	shutdownTimeout time.Duration
}

type app struct {
	cfg             config
	logger          *log.Logger
	db              *pgxpool.Pool
	redis           *redis.Client
	requestsTotal   *prometheus.CounterVec
	requestDuration *prometheus.HistogramVec
	stockUpdates    prometheus.Counter
	cacheInvals     prometheus.Counter
	cacheInvalFails prometheus.Counter
}

type stockItem struct {
	SKU       string  `json:"sku"`
	Name      string  `json:"name"`
	Quantity  int     `json:"quantity"`
	UnitPrice float64 `json:"unit_price"`
}

type addStockRequest struct {
	Items []stockItem `json:"items"`
}

type addStockResponse struct {
	Updated          int      `json:"updated"`
	CacheInvalidated []string `json:"cache_invalidated"`
}

func main() {
	cfg := loadConfig()

	logger, err := newLogger(cfg.logPath)
	if err != nil {
		panic(err)
	}

	ctx := context.Background()

	db, err := pgxpool.New(ctx, cfg.pgDSN)
	if err != nil {
		logger.Fatalf("failed to connect to postgres: %v", err)
	}
	defer db.Close()

	if err := db.Ping(ctx); err != nil {
		logger.Fatalf("postgres ping failed: %v", err)
	}

	rdb := redis.NewClient(&redis.Options{Addr: cfg.redisAddr})
	if err := rdb.Ping(ctx).Err(); err != nil {
		logger.Fatalf("redis ping failed: %v", err)
	}
	defer rdb.Close()

	a := newApp(cfg, logger, db, rdb)

	server := &http.Server{
		Addr:              ":" + cfg.port,
		Handler:           a.routes(),
		ReadHeaderTimeout: 5 * time.Second,
	}

	go func() {
		logger.Printf("new-stock-service listening on %s", server.Addr)
		if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Fatalf("http server failed: %v", err)
		}
	}()

	waitForShutdown(server, logger, cfg.shutdownTimeout)
}

func loadConfig() config {
	return config{
		port:            envOrDefault("PORT", defaultPort),
		logPath:         envOrDefault("LOG_PATH", defaultLogPath),
		pgDSN:           envOrDefault("POSTGRES_DSN", "postgresql://postgres:postgres@inventory-postgres:5432/inventory"),
		redisAddr:       envOrDefault("REDIS_ADDR", "inventory-redis:6379"),
		shutdownTimeout: 10 * time.Second,
	}
}

func newApp(cfg config, logger *log.Logger, db *pgxpool.Pool, rdb *redis.Client) *app {
	requestsTotal := prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "new_stock_service_http_requests_total",
			Help: "Total number of HTTP requests handled by new-stock-service.",
		},
		[]string{"method", "route", "status"},
	)
	requestDuration := prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "new_stock_service_http_request_duration_seconds",
			Help:    "Latency of HTTP requests handled by new-stock-service.",
			Buckets: prometheus.DefBuckets,
		},
		[]string{"method", "route"},
	)
	stockUpdates := prometheus.NewCounter(prometheus.CounterOpts{
		Name: "new_stock_service_stock_updates_total",
		Help: "Total number of stock items upserted into the database.",
	})
	cacheInvals := prometheus.NewCounter(prometheus.CounterOpts{
		Name: "new_stock_service_cache_invalidations_total",
		Help: "Total number of out-of-stock cache entries invalidated in Redis.",
	})
	cacheInvalFails := prometheus.NewCounter(prometheus.CounterOpts{
		Name: "new_stock_service_cache_invalidation_failures_total",
		Help: "Total number of Redis cache invalidation failures.",
	})

	prometheus.MustRegister(requestsTotal, requestDuration, stockUpdates, cacheInvals, cacheInvalFails)

	return &app{
		cfg:             cfg,
		logger:          logger,
		db:              db,
		redis:           rdb,
		requestsTotal:   requestsTotal,
		requestDuration: requestDuration,
		stockUpdates:    stockUpdates,
		cacheInvals:     cacheInvals,
		cacheInvalFails: cacheInvalFails,
	}
}

func (a *app) routes() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/metrics", promhttp.Handler())
	mux.HandleFunc("/healthz", a.withMetrics("/healthz", a.healthHandler))
	mux.HandleFunc("/stock", a.stockHandler)
	return mux
}

func (a *app) withMetrics(route string, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next(rec, r)
		a.requestsTotal.WithLabelValues(r.Method, route, fmt.Sprintf("%d", rec.status)).Inc()
		a.requestDuration.WithLabelValues(r.Method, route).Observe(time.Since(start).Seconds())
	}
}

func (a *app) healthHandler(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (a *app) stockHandler(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodPost:
		a.withMetrics("/stock", a.addStockHandler)(w, r)
	default:
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func (a *app) addStockHandler(w http.ResponseWriter, r *http.Request) {
	var req addStockRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	if err := validateAddStockRequest(req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	ctx := r.Context()
	invalidated := make([]string, 0, len(req.Items))

	for _, item := range req.Items {
		// Upsert: insert new SKU or increment quantity for existing one.
		// Name and unit_price are updated to reflect latest values.
		_, err := a.db.Exec(ctx, `
			INSERT INTO stock (sku, name, quantity, unit_price)
			VALUES ($1, $2, $3, $4)
			ON CONFLICT (sku) DO UPDATE SET
				quantity   = stock.quantity + EXCLUDED.quantity,
				name       = EXCLUDED.name,
				unit_price = EXCLUDED.unit_price
		`, item.SKU, item.Name, item.Quantity, item.UnitPrice)
		if err != nil {
			a.logger.Printf("failed to upsert stock: sku=%s err=%v", item.SKU, err)
			writeError(w, http.StatusInternalServerError, "failed to update stock")
			return
		}

		a.stockUpdates.Inc()
		a.logger.Printf("stock updated: sku=%s quantity_added=%d", item.SKU, item.Quantity)

		// Invalidate the OOS cache entry for this SKU so future order attempts
		// will re-check the database rather than treating it as out-of-stock.
		key := stockCacheKeyPrefix + item.SKU
		deleted, err := a.redis.Del(ctx, key).Result()
		if err != nil {
			a.cacheInvalFails.Inc()
			a.logger.Printf("failed to invalidate cache: key=%s err=%v", key, err)
			// Non-fatal: stock was updated in DB; log and continue.
			continue
		}

		if deleted > 0 {
			a.cacheInvals.Inc()
			invalidated = append(invalidated, item.SKU)
			a.logger.Printf("cache invalidated: key=%s", key)
		}
	}

	writeJSON(w, http.StatusOK, addStockResponse{
		Updated:          len(req.Items),
		CacheInvalidated: invalidated,
	})
}

func validateAddStockRequest(req addStockRequest) error {
	if len(req.Items) == 0 {
		return errors.New("at least one item is required")
	}
	for _, item := range req.Items {
		if item.SKU == "" {
			return errors.New("item sku is required")
		}
		if item.Quantity <= 0 {
			return errors.New("item quantity must be greater than zero")
		}
		if item.UnitPrice < 0 {
			return errors.New("item unit_price must be non-negative")
		}
	}
	return nil
}

func waitForShutdown(server *http.Server, logger *log.Logger, timeout time.Duration) {
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM)
	<-sigs

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	logger.Println("shutdown signal received")
	if err := server.Shutdown(ctx); err != nil {
		logger.Printf("graceful shutdown failed: %v", err)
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

	return log.New(file, "new-stock-service ", log.LstdFlags|log.LUTC), nil
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"error": message})
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func envOrDefault(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(statusCode int) {
	r.status = statusCode
	r.ResponseWriter.WriteHeader(statusCode)
}
