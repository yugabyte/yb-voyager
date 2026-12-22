#!/usr/bin/env bash
# Prints what the yugabytedb control plane recorded for one migration:
# migration_state, step_execution, table_data_progress and metadata.
#
#   scripts/cp-timeline.sh <ysql connection string> <migration uuid | latest>
#
# "latest" is the migration with the newest migration_state entry. Needs psql
# and the step claiming tables (voyager_core.step_execution and the
# step_execution_id columns). The queries are src/cp/yugabytedb/cptest/timeline.sql,
# which the scenario tests print too.
set -euo pipefail

if [ $# -ne 2 ]; then
  echo "usage: $0 <ysql connection string> <migration uuid | latest>" >&2
  exit 2
fi
conn=$1
migration=$2
sql_file="$(cd "$(dirname "$0")/.." && pwd)/src/cp/yugabytedb/cptest/timeline.sql"

if [ "$migration" = latest ]; then
  migration=$(psql "$conn" -X -At -v ON_ERROR_STOP=1 -c \
    "SELECT migration_id FROM voyager_core.migration_state ORDER BY set_at DESC, id DESC LIMIT 1")
  if [ -z "$migration" ]; then
    echo "no migration_state entries in voyager_core" >&2
    exit 1
  fi
fi
# Spliced into the SQL, so only a uuid is accepted.
if ! [[ $migration =~ ^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$ ]]; then
  echo "not a uuid: $migration" >&2
  exit 2
fi

echo "migration $migration"
sed "s/\\\$1/'$migration'/g" "$sql_file" | psql "$conn" -X -q -v ON_ERROR_STOP=1 -P pager=off
