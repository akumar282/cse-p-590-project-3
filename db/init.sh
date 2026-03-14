#!/bin/bash
set -e

BASE=/docker-entrypoint-initdb.d

echo "Installing extensions..."
psql -U "$POSTGRES_USER" -d "$POSTGRES_DB" -f $BASE/metadata/extensions.sql

echo "Creating tables..."
psql -U "$POSTGRES_USER" -d "$POSTGRES_DB" -f $BASE/metadata/tables/users.sql
psql -U "$POSTGRES_USER" -d "$POSTGRES_DB" -f $BASE/metadata/tables/stock.sql
psql -U "$POSTGRES_USER" -d "$POSTGRES_DB" -f $BASE/metadata/tables/orders.sql
psql -U "$POSTGRES_USER" -d "$POSTGRES_DB" -f $BASE/metadata/tables/order_items.sql

echo "Creating user defined table types..."
psql -U "$POSTGRES_USER" -d "$POSTGRES_DB" -f $BASE/metadata/udtt/order_item_input.sql
psql -U "$POSTGRES_USER" -d "$POSTGRES_DB" -f $BASE/metadata/udtt/place_order_result.sql

echo "Creating stored procedures..."
psql -U "$POSTGRES_USER" -d "$POSTGRES_DB" -f $BASE/metadata/sprocs/try_place_order.sql

echo "Loading sample data..."
psql -U "$POSTGRES_USER" -d "$POSTGRES_DB" -f $BASE/sample-data/users.sql
psql -U "$POSTGRES_USER" -d "$POSTGRES_DB" -f $BASE/sample-data/stock.sql
psql -U "$POSTGRES_USER" -d "$POSTGRES_DB" -f $BASE/sample-data/orders.sql
psql -U "$POSTGRES_USER" -d "$POSTGRES_DB" -f $BASE/sample-data/order_items.sql

echo "DB init complete."
