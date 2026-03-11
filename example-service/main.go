package main

import (
	"fmt"
	"log"
	"net/http"
	"os"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

var requests = prometheus.NewCounter(
	prometheus.CounterOpts{
		Name: "example_requests_total",
		Help: "Total number of requests",
	},
)

func main() {

	// ensure log directory exists
	os.MkdirAll("log", os.ModePerm)

	// open log file
	file, err := os.OpenFile("log/server.log", os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0666)
	if err != nil {
		panic(err)
	}

	logger := log.New(file, "example-service ", log.LstdFlags)

	// periodic log writer
	go func() {
		ticker := time.NewTicker(5 * time.Second)
		for range ticker.C {
			logger.Println("heartbeat: service running")
		}
	}()

	// Prometheus metrics
	prometheus.MustRegister(requests)

	http.Handle("/metrics", promhttp.Handler())

	http.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		requests.Inc()
		logger.Println("received request")
		fmt.Fprintf(w, "hello from example-service\n")
	})

	logger.Println("server starting on port 8080")

	http.ListenAndServe(":8080", nil)
}
