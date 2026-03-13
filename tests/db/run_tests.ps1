$DB_CONTAINER = "inventory-postgres"
$DB_USER = "postgres"
$DB_NAME = "inventory"

Write-Host "Running DB tests against $DB_CONTAINER..."

docker cp "$PSScriptRoot\test_try_place_order.sql" "${DB_CONTAINER}:/tmp/test_try_place_order.sql"
docker exec $DB_CONTAINER pg_prove -U $DB_USER -d $DB_NAME /tmp/test_try_place_order.sql
