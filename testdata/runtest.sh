#!/usr/bin/env bash
DATABASES="$PREST_PG_DATABASE secondary-db"

set -euo pipefail
export PGPASSWORD="${PREST_PG_PASS:-}"
export PATH="/usr/local/go/bin:/go/bin:${PATH}"

# -count=1: the integration stacks persist GOCACHE between runs, and a cached
# pass must never stand in for a run against the live servers.
# -p runs packages concurrently, -parallel bounds t.Parallel tests per package.
GO_TEST_FLAGS=(
    -tags prest_test_hooks -v -race -failfast -count=1
    -p "${GO_TEST_P:-4}" -parallel "${GO_TEST_PARALLEL:-8}" -timeout "${GO_TEST_TIMEOUT:-10m}"
)

echo -e "\n\n.:: PRESTD: TESTING STARTING..."
if [ -z ${1+x} ]; then
    go test "${GO_TEST_FLAGS[@]}" ./integration/...
else
    go test "${GO_TEST_FLAGS[@]}" "$@"
fi

for db in $DATABASES; do
    echo -e "\n\n.:: POSTGRES: DROP DATABASE $db"
    psql -h "$PREST_PG_HOST" -p "$PREST_PG_PORT" -U "$PREST_PG_USER" -c "DROP DATABASE IF EXISTS \"$db\";"
done
