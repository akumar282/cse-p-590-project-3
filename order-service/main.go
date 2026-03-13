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

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	amqp "github.com/rabbitmq/amqp091-go"
)

const (
	defaultOrderServicePort = "8081"
	defaultOrderLogPath     = "/logs/order-service.log"
)

type config struct {
	port            string
	logPath         string
	rabbitURL       string
	exchange        string
	orderRoutingKey string
	shutdownTimeout time.Duration
}

type app struct {
	cfg             config
	logger          *log.Logger
	channel         *amqp.Channel
	requestsTotal   *prometheus.CounterVec
	requestDuration *prometheus.HistogramVec
	publishedTotal  prometheus.Counter
	publishFailures prometheus.Counter
}

type orderRequest struct {
	ID          string            `json:"id"`
	CustomerID  string            `json:"customer_id"`
	Source      string            `json:"source"`
	Currency    string            `json:"currency"`
	TotalAmount float64           `json:"total_amount"`
	Metadata    map[string]string `json:"metadata,omitempty"`
	Items       []orderItem       `json:"items"`
}

type orderItem struct {
	SKU       string  `json:"sku"`
	Quantity  int     `json:"quantity"`
	UnitPrice float64 `json:"unit_price"`
}

type queuedOrderMessage struct {
	ID          string            `json:"id"`
	CustomerID  string            `json:"customer_id"`
	Source      string            `json:"source"`
	Currency    string            `json:"currency"`
	TotalAmount float64           `json:"total_amount"`
	Metadata    map[string]string `json:"metadata,omitempty"`
	Items       []orderItem       `json:"items"`
	SubmittedAt time.Time         `json:"submitted_at"`
	Status      string            `json:"status"`
}

func main() {
	cfg := loadConfig()
	logger, err := newLogger(cfg.logPath)
	if err != nil {
		panic(err)
	}

	conn, err := amqp.Dial(cfg.rabbitURL)
	if err != nil {
		logger.Fatalf("failed to connect to rabbitmq: %v", err)
	}
	defer conn.Close()

	channel, err := conn.Channel()
	if err != nil {
		logger.Fatalf("failed to open rabbitmq channel: %v", err)
	}
	defer channel.Close()

	if err := channel.ExchangeDeclare(cfg.exchange, "direct", true, false, false, false, nil); err != nil {
		logger.Fatalf("failed to declare exchange: %v", err)
	}

	app := newApp(cfg, logger, channel)
	server := &http.Server{
		Addr:              ":" + cfg.port,
		Handler:           app.routes(),
		ReadHeaderTimeout: 5 * time.Second,
	}

	go func() {
		logger.Printf("order-service listening on %s", server.Addr)
		if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Fatalf("http server failed: %v", err)
		}
	}()

	waitForShutdown(server, logger, cfg.shutdownTimeout)
}

func loadConfig() config {
	return config{
		port:            envOrDefault("PORT", defaultOrderServicePort),
		logPath:         envOrDefault("LOG_PATH", defaultOrderLogPath),
		rabbitURL:       envOrDefault("RABBITMQ_URL", "amqp://guest:guest@rabbitmq:5672/"),
		exchange:        envOrDefault("RABBITMQ_EXCHANGE", "orders.direct"),
		orderRoutingKey: envOrDefault("ORDER_QUEUE_ROUTING_KEY", "order.message"),
		shutdownTimeout: 10 * time.Second,
	}
}

func newApp(cfg config, logger *log.Logger, channel *amqp.Channel) *app {
	requestsTotal := prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "order_service_http_requests_total",
			Help: "Total number of HTTP requests handled by order-service.",
		},
		[]string{"method", "route", "status"},
	)
	requestDuration := prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "order_service_http_request_duration_seconds",
			Help:    "Latency of HTTP requests handled by order-service.",
			Buckets: prometheus.DefBuckets,
		},
		[]string{"method", "route"},
	)
	publishedTotal := prometheus.NewCounter(
		prometheus.CounterOpts{
			Name: "order_service_messages_published_total",
			Help: "Total number of order messages published to RabbitMQ.",
		},
	)
	publishFailures := prometheus.NewCounter(
		prometheus.CounterOpts{
			Name: "order_service_message_publish_failures_total",
			Help: "Total number of order messages that failed to publish to RabbitMQ.",
		},
	)

	prometheus.MustRegister(requestsTotal, requestDuration, publishedTotal, publishFailures)

	return &app{
		cfg:             cfg,
		logger:          logger,
		channel:         channel,
		requestsTotal:   requestsTotal,
		requestDuration: requestDuration,
		publishedTotal:  publishedTotal,
		publishFailures: publishFailures,
	}
}

func (a *app) routes() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/metrics", promhttp.Handler())
	mux.HandleFunc("/healthz", a.withMetrics("/healthz", a.healthHandler))
	mux.HandleFunc("/orders", a.ordersHandler)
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

func (a *app) ordersHandler(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodPost:
		a.withMetrics("/orders", a.createOrderHandler)(w, r)
	default:
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func (a *app) createOrderHandler(w http.ResponseWriter, r *http.Request) {
	var req orderRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	if req.ID == "" {
		req.ID = fmt.Sprintf("order-%d", time.Now().UTC().UnixNano())
	}
	if req.Source == "" {
		req.Source = "client"
	}
	if req.Currency == "" {
		req.Currency = "USD"
	}
	if err := validateOrderRequest(req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	message := queuedOrderMessage{
		ID:          req.ID,
		CustomerID:  req.CustomerID,
		Source:      req.Source,
		Currency:    req.Currency,
		TotalAmount: req.TotalAmount,
		Metadata:    req.Metadata,
		Items:       req.Items,
		SubmittedAt: time.Now().UTC(),
		Status:      "QUEUED",
	}

	body, err := json.Marshal(message)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to encode order message")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()

	if err := a.channel.PublishWithContext(ctx, a.cfg.exchange, a.cfg.orderRoutingKey, false, false, amqp.Publishing{
		ContentType:  "application/json",
		Body:         body,
		DeliveryMode: amqp.Persistent,
		Timestamp:    time.Now().UTC(),
		MessageId:    req.ID,
	}); err != nil {
		a.publishFailures.Inc()
		a.logger.Printf("failed to publish order message: id=%s err=%v", req.ID, err)
		writeError(w, http.StatusBadGateway, "failed to enqueue order")
		return
	}

	a.publishedTotal.Inc()
	a.logger.Printf("order queued: id=%s routing_key=%s", req.ID, a.cfg.orderRoutingKey)
	writeJSON(w, http.StatusAccepted, map[string]any{
		"order_id":    req.ID,
		"status":      "QUEUED",
		"queue":       "order.queue",
		"routing_key": a.cfg.orderRoutingKey,
		"submitted_at": message.SubmittedAt,
	})
}

func validateOrderRequest(req orderRequest) error {
	if req.CustomerID == "" {
		return errors.New("customer_id is required")
	}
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

	return log.New(file, "order-service ", log.LstdFlags|log.LUTC), nil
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
