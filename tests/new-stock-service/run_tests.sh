#!/bin/bash
set -e

cd "$(dirname "$0")/../../new-stock-service"

go test -v -tags integration -timeout 60s ./new-stock-service/