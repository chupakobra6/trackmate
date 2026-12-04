#!/usr/bin/env sh
set -eu
umask 077

SCRIPT_DIR=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
REPO_ROOT=$(CDPATH= cd -- "$SCRIPT_DIR/.." && pwd)
cd "$REPO_ROOT"

POSTGRES_SERVICE=postgres
API_SERVICE=api
WORKER_SERVICE=worker
MIGRATE_SERVICE=migrate
DB_NAME=trackmate
DB_USER=postgres
LOCK_DIR=""
STAGE_DIR=""
STAGE_DB=""
STAGE_OID=""
PREVIOUS_DB=""
PREVIOUS_OID=""
MIGRATION_ATTEMPTED=0
MIGRATION_CHECKED=0
MIGRATION_ID=""
STOP_ATTEMPTED=0
START_ATTEMPTED=0
RUNNING_CONTAINERS=""

fail() { echo "$*" >&2; exit 1; }
compose() { docker compose -f docker-compose.yml -f docker-compose.local.yml "$@"; }

container_id() { compose ps -q "$1"; }

wait_for_ready() (
  target=$1
  container=${2:-}
  attempts=90
  while [ "$attempts" -gt 0 ]; do
    cid=${container:-$(container_id "$target")} || return 1
    if [ -n "$cid" ]; then
      state=$(docker inspect --format '{{if .State.Health}}{{.State.Health.Status}}{{else}}{{.State.Status}}{{end}}' "$cid") || return 1
      case "$state" in healthy|running) return 0 ;; esac
    fi
    attempts=$((attempts - 1))
    sleep 2
  done
  echo "Timed out waiting for '$target' to become ready." >&2
  return 1
)

restart_original_containers() {
  [ "$(container_id "$POSTGRES_SERVICE")" = "$POSTGRES_CID" ] || return 1
  # Full IDs were recorded before stopping. Start exactly those containers without Compose dependencies.
  docker start $RUNNING_CONTAINERS >/dev/null || return 1
  for original in $RUNNING_CONTAINERS; do
    wait_for_ready "$original" "$original" || return 1
  done
}

pg() { MSYS_NO_PATHCONV=1 docker exec "$POSTGRES_CID" "$@"; }
sql() { pg psql -X -U "$DB_USER" -d "$1" -Atq -v ON_ERROR_STOP=1 -c "$2"; }
database_oid() {
  oid=$(sql postgres "SELECT oid FROM pg_database WHERE datname = '$1'") || return 1
  case "$oid" in *[!0-9]*) return 1 ;; esac
  printf '%s\n' "$oid"
}

read_migration_result() {
  attempts=90
  missing=5
  while [ "$attempts" -gt 0 ]; do
    result=$(docker inspect --type container --format '{{.Id}} {{.State.Status}} {{.State.ExitCode}} {{.Image}} {{index .Config.Labels "com.docker.compose.project"}} {{index .Config.Labels "com.docker.compose.service"}} {{index .Config.Labels "com.docker.compose.oneoff"}}' "$MIGRATION_CONTAINER" 2>/dev/null) || result=""
    if [ -n "$result" ]; then
      missing=5
      IFS=' ' read -r id state exit_code image project service oneoff <<EOF
$result
EOF
      [ "$image" = "$MIGRATION_IMAGE_ID" ] && [ "$project" = "$COMPOSE_PROJECT" ] &&
        [ "$service" = "$MIGRATE_SERVICE" ] && [ "$oneoff" = True ] || return 1
      if [ "$state" = exited ]; then
        [ "${#id}" -eq 64 ] && [ -n "$exit_code" ] || return 1
        case "$id" in *[!0-9a-f]*) return 1 ;; esac
        case "$exit_code" in *[!0-9]*) return 1 ;; esac
        MIGRATION_ID=$id
        MIGRATION_EXIT=$exit_code
        return 0
      fi
      case "$state" in created|running|restarting) ;; *) return 1 ;; esac
    else
      missing=$((missing - 1))
      [ "$missing" -gt 0 ] || return 1
    fi
    attempts=$((attempts - 1))
    [ "$attempts" -eq 0 ] || sleep 1
  done
  return 1
}

rollback_database() {
  current_oid=$(database_oid "$DB_NAME") || return 1
  if [ "$current_oid" = "$PREVIOUS_OID" ]; then
    stage_oid=$(database_oid "$STAGE_DB") || return 1
    [ "$stage_oid" = "$STAGE_OID" ] || return 1
    return 0
  fi
  [ "$current_oid" = "$STAGE_OID" ] || return 1
  previous_oid=$(database_oid "$PREVIOUS_DB") || return 1
  [ "$previous_oid" = "$PREVIOUS_OID" ] || return 1

  # No application startup has been attempted. Preserve both names atomically.
  rename_previous=""
  if [ -n "$PREVIOUS_OID" ]; then
    rename_previous="ALTER DATABASE \"$PREVIOUS_DB\" RENAME TO \"$DB_NAME\";"
  fi
  sql postgres "BEGIN; ALTER DATABASE \"$DB_NAME\" RENAME TO \"$STAGE_DB\"; $rename_previous
    DO \$\$ BEGIN
      IF NOT EXISTS (SELECT FROM pg_database WHERE datname = '$STAGE_DB' AND oid::text = '$STAGE_OID')
         OR coalesce((SELECT oid::text FROM pg_database WHERE datname = '$DB_NAME'), '') <> '$PREVIOUS_OID'
      THEN RAISE EXCEPTION 'Restore rollback changed unexpected databases'; END IF;
    END \$\$; COMMIT;"
}

clean_staging() {
  if [ -n "$MIGRATION_ID" ]; then
    docker rm "$MIGRATION_ID" >/dev/null || return 1
  fi
  if [ -n "$STAGE_DB" ]; then
    owned_oid=$(database_oid "$STAGE_DB") || return 1
    if [ -n "$owned_oid" ]; then
      [ "$owned_oid" = "$STAGE_OID" ] || return 1
      sql postgres "DROP DATABASE \"$STAGE_DB\"" || return 1
    fi
  fi
  if [ -n "$STAGE_DIR" ]; then
    pg rm -f "$STAGE_DIR/archive.dump" "$STAGE_DIR/receipt" "$STAGE_DIR/receipt.new" || return 1
    pg rmdir "$STAGE_DIR" || return 1
  fi
  pg rmdir "$LOCK_DIR"
}

cleanup() {
  status=$?
  trap - EXIT
  set +e
  if [ -n "$LOCK_DIR" ]; then
    if [ "$status" -ne 0 ] && [ "$STOP_ATTEMPTED" -eq 1 ]; then
      if [ "$MIGRATION_ATTEMPTED" -eq 1 ] && [ -z "$MIGRATION_ID" ]; then
        if [ "$MIGRATION_CHECKED" -eq 0 ]; then read_migration_result || true; fi
        if [ -z "$MIGRATION_ID" ]; then
          echo "Could not confirm termination of migration '$MIGRATION_CONTAINER'. Applications remain stopped. Verify the migration before rolling back. Both database names are in $STAGE_DIR/receipt." >&2
          exit "$status"
        fi
      fi
      if [ "$START_ATTEMPTED" -eq 1 ]; then
        compose stop "$API_SERVICE" "$WORKER_SERVICE" >/dev/null ||
          echo "Could not stop application services after startup failure." >&2
        echo "Startup failed. Kept '$DB_NAME' and the previous database '$PREVIOUS_DB' if present. Review writes before rollback." >&2
      elif ! rollback_database; then
        echo "Could not confirm rollback. Left the applications and restore files for recovery: $STAGE_DIR" >&2
        exit "$status"
      else
        echo "Original database state confirmed."
        if [ -n "$RUNNING_CONTAINERS" ]; then
          if restart_original_containers; then
            echo "Previously running application containers are ready."
          else
            echo "Previous database is restored, but readiness of the previous application containers was not confirmed." >&2
          fi
        fi
      fi
    fi
    if ! clean_staging; then
      echo "Could not clean owned restore files. Inspect $LOCK_DIR and check its recovery receipt if present." >&2
      [ "$status" -ne 0 ] || status=1
    fi
  fi
  exit "$status"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

# The local Compose stack configures these same database and service names.
[ "${TRACKMATE_POSTGRES_SERVICE:-postgres}" = postgres ] &&
  [ "${TRACKMATE_API_SERVICE:-api}" = api ] &&
  [ "${TRACKMATE_WORKER_SERVICE:-worker}" = worker ] &&
  [ "${TRACKMATE_MIGRATE_SERVICE:-migrate}" = migrate ] &&
  [ "${TRACKMATE_DB_NAME:-trackmate}" = trackmate ] &&
  [ "${TRACKMATE_DB_USER:-postgres}" = postgres ] ||
  fail "Local Trackmate restore does not support alternate database or service names."
case "${COMPOSE_FILE:-}" in ""|docker-compose.yml:docker-compose.local.yml) ;; *) fail "Local Trackmate restore requires docker-compose.yml and docker-compose.local.yml." ;; esac

[ $# -eq 1 ] || fail "Usage: sh scripts/restore_docker_db.sh DUMP_FILE"
DUMP_PATH=$1
case "$DUMP_PATH" in /* | [A-Za-z]:/*) ;; *) DUMP_PATH=$REPO_ROOT/$DUMP_PATH ;; esac
[ -f "$DUMP_PATH" ] || fail "Dump file not found: $DUMP_PATH"
for migration in "$REPO_ROOT"/migrations/*.sql; do
  version=${migration##*/}
  version=${version%%_*}
  case "$version" in *[!0-9]* | "") fail "Invalid repository migration: $migration" ;; esac
  latest_version=$version
done

EXPECTED_SHA=""
if [ -e "$DUMP_PATH.sha256" ] || [ -L "$DUMP_PATH.sha256" ]; then
  [ -f "$DUMP_PATH.sha256" ] || fail "Not a regular SHA-256 sidecar: $DUMP_PATH.sha256"
  EXPECTED_SHA=$(LC_ALL=C awk '
    NR == 1 { digest=$1; sub(/^\\/, "", digest) }
    END { if (NR != 1 || length(digest) != 64 || digest ~ /[^0-9a-fA-F]/) exit 1; print tolower(digest) }
  ' "$DUMP_PATH.sha256") || fail "Invalid SHA-256 sidecar: $DUMP_PATH.sha256"
fi

# Preserve the existing PostgreSQL container and pin all database operations to it.
compose up -d --no-recreate "$POSTGRES_SERVICE" >/dev/null
wait_for_ready "$POSTGRES_SERVICE"
POSTGRES_CID=$(container_id "$POSTGRES_SERVICE")
[ -n "$POSTGRES_CID" ] || fail "Unable to locate the PostgreSQL container."
lock_dir="/tmp/trackmate_restore_${DB_NAME}.lock"
pg mkdir -m 700 "$lock_dir" || fail "Could not reserve PostgreSQL restore lock: $lock_dir"
LOCK_DIR=$lock_dir
STAGE_DIR=$(pg mktemp -d "$LOCK_DIR/stage.XXXXXXXX")
case "$STAGE_DIR" in "$LOCK_DIR"/stage.*) ;; *) fail "Invalid staging path returned by PostgreSQL container." ;; esac
suffix=${STAGE_DIR##*.}
case "$suffix" in *[!a-zA-Z0-9]* | "") fail "Invalid staging directory returned by PostgreSQL container." ;; esac
[ "${#suffix}" -eq 8 ] || fail "Invalid staging directory returned by PostgreSQL container."
STAGE_DB=trackmate_restore_${suffix}_stage
PREVIOUS_DB=trackmate_restore_${suffix}_previous
MIGRATION_CONTAINER=trackmate-restore-${suffix}-migrate
PREVIOUS_OID=$(database_oid "$DB_NAME")
write_receipt() {
  printf '%s\n' "target=$DB_NAME" "target_oid=$PREVIOUS_OID" "stage=$STAGE_DB" "stage_oid=$STAGE_OID" \
    "previous=$PREVIOUS_DB" "migration=$MIGRATION_CONTAINER" |
    MSYS_NO_PATHCONV=1 docker exec -i "$POSTGRES_CID" sh -c 'umask 077; cat > "$1.new" && mv "$1.new" "$1"' sh "$STAGE_DIR/receipt"
}
write_receipt
archive=$STAGE_DIR/archive.dump
MSYS_NO_PATHCONV=1 docker cp "$DUMP_PATH" "$POSTGRES_CID:$archive"
if [ -n "$EXPECTED_SHA" ]; then
  computed=$(pg sha256sum "$archive")
  [ "${computed%% *}" = "$EXPECTED_SHA" ] || fail "SHA-256 mismatch for $DUMP_PATH"
fi

sql postgres "CREATE DATABASE \"$STAGE_DB\" TEMPLATE template0"
STAGE_OID=$(database_oid "$STAGE_DB")
[ -n "$STAGE_OID" ] || fail "Could not confirm the staging database."
write_receipt
echo "Restoring archive into isolated database '$STAGE_DB' before stopping applications."
pg pg_restore -U "$DB_USER" -d "$STAGE_DB" --single-transaction --no-owner --no-privileges "$archive" </dev/null

# Core columns and relations exist in the final Alembic schema and Go baseline.
# Check the dump before Goose can create an otherwise empty Trackmate schema.
schema=$(sql "$STAGE_DB" "SELECT
  to_regclass('public.goose_db_version') IS NOT NULL,
  to_regclass('public.alembic_version') IS NOT NULL,
  NOT EXISTS (
    SELECT FROM (VALUES ('workspace_groups','chat_id'), ('workspace_groups','setup_message_id'),
      ('topic_bindings','topic_key'), ('participants','user_id'), ('daily_tasks','task_date'),
      ('daily_task_alerts','dispatch_status'), ('progress_events','event_type'), ('pending_inputs','kind')) AS required(table_name,column_name)
    LEFT JOIN information_schema.columns c ON c.table_schema='public' AND c.table_name=required.table_name AND c.column_name=required.column_name
    WHERE c.column_name IS NULL
  )")
identity=f
case "$schema" in
  't|'?'|t') identity=$(sql "$STAGE_DB" "SELECT coalesce((SELECT is_applied FROM public.goose_db_version WHERE version_id=202605280001 ORDER BY id DESC LIMIT 1), false)") ;;
esac
if [ "$identity" != t ]; then
  case "$schema" in
    ?'|t|t') identity=$(sql "$STAGE_DB" "SELECT count(*)=1 AND bool_and(version_num IN ('20260408_0002','20260409_0003','20260412_0004')) FROM public.alembic_version") ;;
  esac
fi
[ "$identity" = t ] || fail "Archive does not contain a recognized Trackmate schema. The original database was preserved."

COMPOSE_PROJECT=$(docker inspect --format '{{index .Config.Labels "com.docker.compose.project"}}' "$POSTGRES_CID")
[ -n "$COMPOSE_PROJECT" ] || fail "Could not verify the local Compose project."
compose build "$MIGRATE_SERVICE" >/dev/null
migration_images=$(compose config --images "$MIGRATE_SERVICE")
# The image list can also include postgres, even when only migrate was named.
migration_image=$(printf '%s\n' "$migration_images" | LC_ALL=C awk -v project="$COMPOSE_PROJECT" -v service="$MIGRATE_SERVICE" '
  $0 == project "-" service || $0 == project "_" service { image=$0; found++ }
  END { if (found != 1) exit 1; print image }
') || fail "Could not locate the built migration image."
MIGRATION_IMAGE_ID=$(docker image inspect --format '{{.Id}}' "$migration_image")
[ -n "$MIGRATION_IMAGE_ID" ] || fail "Could not verify the built migration image."

# Remember only services that were running. Unknown lifecycle states block cutover.
for service in "$API_SERVICE" "$WORKER_SERVICE"; do
  instances=$(compose ps --all -q "$service")
  for cid in $instances; do
    [ "${#cid}" -eq 64 ] || fail "Could not identify the existing container for '$service'."
    case "$cid" in *[!0-9a-f]*) fail "Could not identify the existing container for '$service'." ;; esac
    state=$(docker inspect --format '{{.State.Status}}' "$cid")
    case "$state" in
      running) RUNNING_CONTAINERS="$RUNNING_CONTAINERS $cid" ;;
      created|exited|dead) ;;
      *) fail "Cannot restore while service '$service' has container state '$state'." ;;
    esac
  done
done
[ "$(container_id "$POSTGRES_SERVICE")" = "$POSTGRES_CID" ] || fail "PostgreSQL container changed before cutover."
[ "$(database_oid "$DB_NAME")" = "$PREVIOUS_OID" ] || fail "Target database changed before cutover."
STOP_ATTEMPTED=1
compose stop "$API_SERVICE" "$WORKER_SERVICE" >/dev/null || exit "$?"
[ "$(container_id "$POSTGRES_SERVICE")" = "$POSTGRES_CID" ] || fail "PostgreSQL container changed during cutover."
rename_previous=""
if [ -n "$PREVIOUS_OID" ]; then
  sql postgres "SELECT pg_terminate_backend(pid,5000) FROM pg_stat_activity WHERE datid::text = '$PREVIOUS_OID' AND pid <> pg_backend_pid()" >/dev/null
  rename_previous="ALTER DATABASE \"$DB_NAME\" RENAME TO \"$PREVIOUS_DB\";"
fi
sql postgres "BEGIN; $rename_previous ALTER DATABASE \"$STAGE_DB\" RENAME TO \"$DB_NAME\";
  DO \$\$ BEGIN
    IF NOT EXISTS (SELECT FROM pg_database WHERE datname = '$DB_NAME' AND oid::text = '$STAGE_OID')
       OR coalesce((SELECT oid::text FROM pg_database WHERE datname = '$PREVIOUS_DB'), '') <> '$PREVIOUS_OID'
    THEN RAISE EXCEPTION 'Restore cutover changed unexpected databases'; END IF;
  END \$\$; COMMIT;"
[ -z "$PREVIOUS_OID" ] || echo "Previous database retained for rollback as '$PREVIOUS_DB'."

echo "Running migrations before starting application services."
MIGRATION_ATTEMPTED=1
compose run -d -T --no-deps --pull never --name "$MIGRATION_CONTAINER" "$MIGRATE_SERVICE" </dev/null >/dev/null || true
read_migration_result || { MIGRATION_CHECKED=1; fail "Migration status is unknown."; }
MIGRATION_CHECKED=1
[ "$MIGRATION_EXIT" -eq 0 ] || fail "Migration '$MIGRATION_CONTAINER' failed with exit status $MIGRATION_EXIT."
migrated=$(sql "$DB_NAME" "SELECT current_database() = '$DB_NAME' AND coalesce((SELECT is_applied FROM public.goose_db_version WHERE version_id=$latest_version ORDER BY id DESC LIMIT 1), false)")
[ "$migrated" = t ] && [ "$(database_oid "$DB_NAME")" = "$STAGE_OID" ] || fail "Restored database did not receive expected Trackmate migrations."
[ "$(container_id "$POSTGRES_SERVICE")" = "$POSTGRES_CID" ] || fail "PostgreSQL container changed after migration."

echo "Starting application services."
START_ATTEMPTED=1
compose up -d --no-deps --no-recreate "$API_SERVICE" "$WORKER_SERVICE" >/dev/null
wait_for_ready "$API_SERVICE"
wait_for_ready "$WORKER_SERVICE"
echo "Restore complete."
