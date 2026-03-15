package main

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	amqp "github.com/rabbitmq/amqp091-go"
)

const (
	defaultPort          = "8085"
	defaultLogPath       = "/logs/order-email-service.log"
	defaultConsumerCount = 1
	defaultPrefetch      = 5
)

type config struct {
	port              string
	logPath           string
	rabbitURL         string
	exchange          string
	dlqName           string
	dlqRoutingKey     string
	consumerCount     int
	prefetchCount     int
	shutdownTimeout   time.Duration
}

type app struct {
	cfg          config
	logger       *log.Logger
	processed    prometheus.Counter
	successTotal prometheus.Counter
	failureTotal prometheus.Counter
}

type failedOrder struct {
	ID         string `json:"id"`
	CustomerID string `json:"customer_id"`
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

	topoCh, err := conn.Channel()
	if err != nil {
		logger.Fatalf("failed to open rabbitmq channel for topology: %v", err)
	}
	if err := declareTopology(topoCh, cfg); err != nil {
		logger.Fatalf("failed to declare topology: %v", err)
	}
	topoCh.Close()

	a := newApp(cfg, logger)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	server := &http.Server{
		Addr:              ":" + cfg.port,
		Handler:           a.routes(),
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() {
		logger.Printf("order-email-service listening on %s", server.Addr)
		if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Fatalf("http server failed: %v", err)
		}
	}()

	var wg sync.WaitGroup
	for i := range cfg.consumerCount {
		ch, chErr := conn.Channel()
		if chErr != nil {
			logger.Fatalf("failed to open consumer channel %d: %v", i, chErr)
		}
		if qosErr := ch.Qos(cfg.prefetchCount, 0, false); qosErr != nil {
			logger.Fatalf("failed to set qos on channel %d: %v", i, qosErr)
		}
		deliveries, consumeErr := ch.Consume(cfg.dlqName, "", false, false, false, false, nil)
		if consumeErr != nil {
			logger.Fatalf("failed to consume dlq on channel %d: %v", i, consumeErr)
		}

		wg.Add(1)
		go func(ch *amqp.Channel, deliveries <-chan amqp.Delivery) {
			defer wg.Done()
			defer ch.Close()
			a.runConsumer(ctx, deliveries)
		}(ch, deliveries)
	}

	<-ctx.Done()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), cfg.shutdownTimeout)
	defer cancel()
	_ = server.Shutdown(shutdownCtx)
	wg.Wait()
	logger.Println("order-email-service shutdown complete")
}

func loadConfig() config {
	consumerCount, _ := strconv.Atoi(envOrDefault("CONSUMER_COUNT", strconv.Itoa(defaultConsumerCount)))
	prefetch, _ := strconv.Atoi(envOrDefault("PREFETCH_COUNT", strconv.Itoa(defaultPrefetch)))
	if consumerCount <= 0 {
		consumerCount = defaultConsumerCount
	}
	if prefetch <= 0 {
		prefetch = defaultPrefetch
	}
	return config{
		port:            envOrDefault("PORT", defaultPort),
		logPath:         envOrDefault("LOG_PATH", defaultLogPath),
		rabbitURL:       envOrDefault("RABBITMQ_URL", "amqp://guest:guest@rabbitmq:5672/"),
		exchange:        envOrDefault("RABBITMQ_EXCHANGE", "orders.direct"),
		dlqName:         envOrDefault("ORDER_DLQ_NAME", "order.dlq"),
		dlqRoutingKey:   envOrDefault("ORDER_DLQ_ROUTING_KEY", "order.failed"),
		consumerCount:   consumerCount,
		prefetchCount:   prefetch,
		shutdownTimeout: 10 * time.Second,
	}
}

func declareTopology(ch *amqp.Channel, cfg config) error {
	if err := ch.ExchangeDeclare(cfg.exchange, "direct", true, false, false, false, nil); err != nil {
		return err
	}
	if _, err := ch.QueueDeclare(cfg.dlqName, true, false, false, false, nil); err != nil {
		return err
	}
	return ch.QueueBind(cfg.dlqName, cfg.dlqRoutingKey, cfg.exchange, false, nil)
}

func newApp(cfg config, logger *log.Logger) *app {
	processed := prometheus.NewCounter(prometheus.CounterOpts{
		Name: "order_email_service_dlq_messages_processed_total",
		Help: "Total messages consumed from the order DLQ.",
	})
	success := prometheus.NewCounter(prometheus.CounterOpts{
		Name: "order_email_service_notifications_sent_total",
		Help: "Total notifications successfully sent for DLQ messages.",
	})
	failure := prometheus.NewCounter(prometheus.CounterOpts{
		Name: "order_email_service_notification_failures_total",
		Help: "Total notification failures for DLQ messages.",
	})
	prometheus.MustRegister(processed, success, failure)

	return &app{cfg: cfg, logger: logger, processed: processed, successTotal: success, failureTotal: failure}
}

func (a *app) routes() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/metrics", promhttp.Handler())
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ok"}`))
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
			a.processDelivery(d)
		}
	}
}

func (a *app) processDelivery(d amqp.Delivery) {
	a.processed.Inc()

	var msg failedOrder
	if err := json.Unmarshal(d.Body, &msg); err != nil {
		a.failureTotal.Inc()
		a.logger.Printf("invalid DLQ message body: err=%v", err)
		_ = d.Ack(false)
		return
	}

	if msg.ID == "" {
		a.failureTotal.Inc()
		a.logger.Printf("DLQ message missing order id")
		_ = d.Ack(false)
		return
	}

	// Stub notification send. Replace with SES/provider call later.
	a.logger.Printf("email notification sent for failed order: id=%s customer=%s", msg.ID, msg.CustomerID)
	a.successTotal.Inc()
	_ = d.Ack(false)
}

func newLogger(logPath string) (*log.Logger, error) {
	if err := os.MkdirAll(filepath.Dir(logPath), os.ModePerm); err != nil {
		return nil, err
	}
	file, err := os.OpenFile(logPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o666)
	if err != nil {
		return nil, err
	}
	return log.New(file, "order-email-service ", log.LstdFlags|log.LUTC), nil
}

func envOrDefault(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}
