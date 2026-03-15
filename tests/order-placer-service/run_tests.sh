#!/bin/bash
set -e

cd "$(dirname "$0")/../../order-placer-service"

go test -v -tags integration -timeout 60s .
