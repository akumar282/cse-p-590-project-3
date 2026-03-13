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
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	amqp "github.com/rabbitmq/amqp091-go"
)

const (
	defaultQueueServicePort = "8082"
	defaultQueueLogPath     = "/logs/order-queue-service.log"
)

type config struct {
	port                 string
	logPath              string
	rabbitURL            string
	exchange             string
	orderQueue           string
	orderRoutingKey      string
	deadLetterQueue      string
	deadLetterRoutingKey string
	resultQueue          string
	resultRoutingKey     string
	refreshInterval      time.Duration
}

type app struct {
	cfg             config
	logger          *log.Logger
	channel         *amqp.Channel
	queueDepth      *prometheus.GaugeVec
	topologyDeclares prometheus.Counter
	topologyErrors  prometheus.Counter
}

type queueState struct {
	Name     string `json:"name"`
	Messages int    `json:"messages"`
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

	app := newApp(cfg, logger, channel)
	if err := app.declareTopology(); err != nil {
		logger.Fatalf("failed to declare rabbitmq topology: %v", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	go app.pollQueueDepth(ctx)

	server := &http.Server{
		Addr:              ":" + cfg.port,
		Handler:           app.routes(),
		ReadHeaderTimeout: 5 * time.Second,
	}

	go func() {
		logger.Printf("order-queue-service listening on %s", server.Addr)
		if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Fatalf("http server failed: %v", err)
		}
	}()

	<-ctx.Done()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = server.Shutdown(shutdownCtx)
}

func loadConfig() config {
	return config{
		port:                 envOrDefault("PORT", defaultQueueServicePort),
		logPath:              envOrDefault("LOG_PATH", defaultQueueLogPath),
		rabbitURL:            envOrDefault("RABBITMQ_URL", "amqp://guest:guest@rabbitmq:5672/"),
		exchange:             envOrDefault("RABBITMQ_EXCHANGE", "orders.direct"),
		orderQueue:           envOrDefault("ORDER_QUEUE_NAME", "order.queue"),
		orderRoutingKey:      envOrDefault("ORDER_QUEUE_ROUTING_KEY", "order.message"),
		deadLetterQueue:      envOrDefault("ORDER_DLQ_NAME", "order.dlq"),
		deadLetterRoutingKey: envOrDefault("ORDER_DLQ_ROUTING_KEY", "order.failed"),
		resultQueue:          envOrDefault("ORDER_RESULT_QUEUE_NAME", "order-result-notification.queue"),
		resultRoutingKey:     envOrDefault("ORDER_RESULT_ROUTING_KEY", "order.result"),
		refreshInterval:      5 * time.Second,
	}
}

func newApp(cfg config, logger *log.Logger, channel *amqp.Channel) *app {
	queueDepth := prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "order_queue_service_queue_depth",
			Help: "Current number of messages in RabbitMQ queues managed by order-queue-service.",
		},
		[]string{"queue"},
	)
	topologyDeclares := prometheus.NewCounter(
		prometheus.CounterOpts{
			Name: "order_queue_service_topology_declares_total",
			Help: "Total number of successful topology declaration runs.",
		},
	)
	topologyErrors := prometheus.NewCounter(
		prometheus.CounterOpts{
			Name: "order_queue_service_topology_errors_total",
			Help: "Total number of topology or inspection errors.",
		},
	)

	prometheus.MustRegister(queueDepth, topologyDeclares, topologyErrors)

	return &app{
		cfg:              cfg,
		logger:           logger,
		channel:          channel,
		queueDepth:       queueDepth,
		topologyDeclares: topologyDeclares,
		topologyErrors:   topologyErrors,
	}
}

func (a *app) routes() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/metrics", promhttp.Handler())
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("/queues", a.queueStateHandler)
	return mux
}

func (a *app) declareTopology() error {
	if err := a.channel.ExchangeDeclare(a.cfg.exchange, "direct", true, false, false, false, nil); err != nil {
		a.topologyErrors.Inc()
		return err
	}

	orderArgs := amqp.Table{
		"x-dead-letter-exchange":    a.cfg.exchange,
		"x-dead-letter-routing-key": a.cfg.deadLetterRoutingKey,
	}
	if _, err := a.channel.QueueDeclare(a.cfg.orderQueue, true, false, false, false, orderArgs); err != nil {
		a.topologyErrors.Inc()
		return err
	}
	if err := a.channel.QueueBind(a.cfg.orderQueue, a.cfg.orderRoutingKey, a.cfg.exchange, false, nil); err != nil {
		a.topologyErrors.Inc()
		return err
	}

	if _, err := a.channel.QueueDeclare(a.cfg.deadLetterQueue, true, false, false, false, nil); err != nil {
		a.topologyErrors.Inc()
		return err
	}
	if err := a.channel.QueueBind(a.cfg.deadLetterQueue, a.cfg.deadLetterRoutingKey, a.cfg.exchange, false, nil); err != nil {
		a.topologyErrors.Inc()
		return err
	}

	resultArgs := amqp.Table{
		"x-dead-letter-exchange":    a.cfg.exchange,
		"x-dead-letter-routing-key": a.cfg.deadLetterRoutingKey,
	}
	if _, err := a.channel.QueueDeclare(a.cfg.resultQueue, true, false, false, false, resultArgs); err != nil {
		a.topologyErrors.Inc()
		return err
	}
	if err := a.channel.QueueBind(a.cfg.resultQueue, a.cfg.resultRoutingKey, a.cfg.exchange, false, nil); err != nil {
		a.topologyErrors.Inc()
		return err
	}

	a.topologyDeclares.Inc()
	a.logger.Printf("queue topology ready: order=%s dlq=%s result=%s", a.cfg.orderQueue, a.cfg.deadLetterQueue, a.cfg.resultQueue)
	return nil
}

func (a *app) pollQueueDepth(ctx context.Context) {
	ticker := time.NewTicker(a.cfg.refreshInterval)
	defer ticker.Stop()

	a.refreshQueueDepth()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			a.refreshQueueDepth()
		}
	}
}

func (a *app) refreshQueueDepth() {
	for _, queueName := range []string{a.cfg.orderQueue, a.cfg.deadLetterQueue, a.cfg.resultQueue} {
		state, err := a.channel.QueueInspect(queueName)
		if err != nil {
			a.topologyErrors.Inc()
			a.logger.Printf("failed to inspect queue %s: %v", queueName, err)
			continue
		}
		a.queueDepth.WithLabelValues(queueName).Set(float64(state.Messages))
	}
}

func (a *app) queueStateHandler(w http.ResponseWriter, r *http.Request) {
	states := make([]queueState, 0, 3)
	for _, queueName := range []string{a.cfg.orderQueue, a.cfg.deadLetterQueue, a.cfg.resultQueue} {
		state, err := a.channel.QueueInspect(queueName)
		if err != nil {
			a.topologyErrors.Inc()
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": "failed to inspect queues"})
			return
		}
		states = append(states, queueState{Name: state.Name, Messages: state.Messages})
	}

	writeJSON(w, http.StatusOK, map[string]any{"queues": states})
}

func newLogger(logPath string) (*log.Logger, error) {
	if err := os.MkdirAll(filepath.Dir(logPath), os.ModePerm); err != nil {
		return nil, err
	}
	file, err := os.OpenFile(logPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o666)
	if err != nil {
		return nil, err
	}
	return log.New(file, "order-queue-service ", log.LstdFlags|log.LUTC), nil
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
