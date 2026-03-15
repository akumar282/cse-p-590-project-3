#!/bin/bash
# Run order-placer-service integration tests against the live docker-compose stack.
# Usage: ./tests/order-placer/run_tests.sh
# Prerequisites: docker compose up (all services, including order-placer-service)
set -e

cd "$(dirname "$0")/../../order-placer-service"

go test -v -tags integration -timeout 60s .
