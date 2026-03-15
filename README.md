# Project 3 Web API

## Local Development Stack

### Tech choices
- Docker + Docker Compose
- PostgreSQL
- Redis
- RabbitMQ (for order event flow)
- Prometheus + Grafana (metrics)
- Fluent Bit sidecars + Loki (logs)
- Configuration via `.env` (see `.env.example`)

### Quick start
1. Copy `.env.example` to `.env` and update values as needed.
2. Start the stack:
   - `docker compose up --build`
3. Access:
   - App services: `http://localhost:8080`, `http://localhost:8081`, `http://localhost:8082`
   - RabbitMQ UI: `http://localhost:15672`
   - Prometheus: `http://localhost:9090`
   - Grafana: `http://localhost:3000`
   - Loki API: `http://localhost:3100`

### Sidecar logging pattern (Compose)
Each app has its own Fluent Bit sidecar service and its own log volume:
- `example-service` + `example-service-fluentbit`
- `order-service` + `order-service-fluentbit`
- `order-queue-service` + `order-queue-service-fluentbit`

### Metrics
Prometheus scrapes:
- `example-service:8080/metrics`
- `order-service:8081/metrics`
- `order-queue-service:8082/metrics`
- `postgres-exporter:9187`

Grafana is pre-provisioned with Prometheus and Loki datasources.

## Production Infrastructure (Kubernetes)

Kubernetes manifests are in `k8s/base` and include:
- Namespace + config maps
- `order-service` deployment/service with Fluent Bit sidecar
- `order-queue-service` deployment/service with Fluent Bit sidecar
- Loki, Prometheus, and Grafana deployments/services
- Example external dependency secret template for AWS managed services:
  - AmazonMQ (RabbitMQ-compatible)
  - ElastiCache Valkey
  - Aurora PostgreSQL (RDS)

Apply with:
- `kubectl apply -k k8s/base`

Before applying, create a real secret from:
- `k8s/base/config/external-dependencies-secret.example.yaml`

## Notes
- Existing CDK stack (`project-3-web-api.go`) currently targets ECS/Fargate and does not match the Kubernetes production target.
- App services still load runtime config from env vars. The manifests mount YAML config (`/etc/inventory/config.yaml`) for the next step if you want full in-app YAML-based config parsing with `gopkg.in/yaml.v3`.
