#!/usr/bin/env bash
# Runs db-role.sql in Immich's Postgres container, as the superuser over the
# container's local socket: creates the read-only role locked_mover_ro.
#
#   LOCKED_MOVER_DB_PASSWORD=... ./db-role.sh <postgres container>
#   LOCKED_MOVER_DB_PASSWORD=... ./db-role.sh immich_test_postgres
set -euo pipefail

container=${1:?usage: LOCKED_MOVER_DB_PASSWORD=... $0 <postgres container>}
: "${LOCKED_MOVER_DB_PASSWORD:?set LOCKED_MOVER_DB_PASSWORD}"

# -e without a value passes this shell's variable through, so the password is
# not on docker's command line either.
docker exec -i -e LOCKED_MOVER_DB_PASSWORD "$container" \
  psql -v ON_ERROR_STOP=1 -q -U postgres -d immich < "$(dirname "$0")/db-role.sql"
