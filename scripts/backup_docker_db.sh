#!/usr/bin/env sh
set -eu

# Database dumps and their metadata can contain sensitive production data.
umask 077

SCRIPT_DIR=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
REPO_ROOT=$(CDPATH= cd -- "$SCRIPT_DIR/.." && pwd)
cd "$REPO_ROOT"

POSTGRES_SERVICE=${TRACKMATE_POSTGRES_SERVICE:-postgres}
API_SERVICE=${TRACKMATE_API_SERVICE:-api}
WORKER_SERVICE=${TRACKMATE_WORKER_SERVICE:-worker}
DB_NAME=${TRACKMATE_DB_NAME:-trackmate}
DB_USER=${TRACKMATE_DB_USER:-postgres}

OUTPUT_PATH=""
FORCE=0
STOP_APP=0
SUCCESS=0
API_WAS_RUNNING=0
WORKER_WAS_RUNNING=0
APP_STOP_ATTEMPTED=0
TEMP_ARCHIVE=""
STAGE_DIR=""

usage() {
  cat <<'EOF'
Usage: sh scripts/backup_docker_db.sh [--output PATH] [--force] [--stop-app]

Creates a logical Postgres dump from the Docker Compose postgres service.

Options:
  --output PATH  Write the dump to PATH. Defaults to backups/trackmate_<UTC timestamp>.dump
                 PATH must not contain a line feed.
  --force        Replace an existing backup after the new dump passes verification.
  --stop-app     Stop api/worker before dumping. On success they stay stopped for cutover.
  --help         Show this help.
EOF
}

validate_service_name() {
  case "$2" in
    *[!A-Za-z0-9_-]* | "")
      echo "Invalid $1: $2" >&2
      exit 1
      ;;
  esac
}

validate_identifier() {
  case "$2" in
    *[!A-Za-z0-9_]* | "")
      echo "Invalid $1: $2" >&2
      exit 1
      ;;
  esac
}

is_absolute_path() {
  case "$1" in
    /* | [A-Za-z]:/*)
      return 0
      ;;
    *)
      return 1
      ;;
  esac
}

resolve_path() {
  if is_absolute_path "$1"; then
    printf '%s\n' "$1"
  else
    printf '%s/%s\n' "$REPO_ROOT" "$1"
  fi
}

app_was_running() (
  set -f
  declared=0
  for configured in $CONFIGURED_SERVICES; do
    if [ "$configured" = "$1" ]; then
      declared=1
      break
    fi
  done
  if [ "$declared" -eq 0 ]; then
    printf '0\n'
    exit 0
  fi
  instances=$(docker compose ps --all -q "$1") || {
    echo "Could not list containers for service '$1'." >&2
    exit 1
  }
  if [ -z "$instances" ]; then
    printf '0\n'
    exit 0
  fi
  states=$(docker inspect --format '{{.State.Status}}' $instances) || {
    echo "Could not inspect containers for service '$1'." >&2
    exit 1
  }
  if [ -z "$states" ]; then
    echo "No container state reported for service '$1'." >&2
    exit 1
  fi
  running=0
  for state in $states; do
    case "$state" in
      running) running=1 ;;
      created|exited|dead) ;;
      *)
        echo "Cannot prepare cutover while service '$1' has container state '$state'." >&2
        exit 1
        ;;
    esac
  done
  printf '%s\n' "$running"
)

container_id() {
  docker compose ps -q "$1" 2>/dev/null || true
}

is_service_running() {
  cid=$(container_id "$1")
  [ -n "$cid" ] || return 1
  state=$(docker inspect --format '{{.State.Status}}' "$cid" 2>/dev/null || true)
  [ "$state" = "running" ]
}

wait_for_service() {
  service_name=$1
  attempts=${2:-60}
  while [ "$attempts" -gt 0 ]; do
    cid=$(container_id "$service_name")
    if [ -n "$cid" ]; then
      status=$(docker inspect --format '{{if .State.Health}}{{.State.Health.Status}}{{else}}{{.State.Status}}{{end}}' "$cid" 2>/dev/null || true)
      if [ "$status" = "healthy" ] || [ "$status" = "running" ]; then
        return 0
      fi
    fi
    attempts=$((attempts - 1))
    sleep 2
  done
  echo "Timed out waiting for service '$service_name' to become ready." >&2
  exit 1
}

write_checksum() {
  target=$1
  target_dir=$(dirname "$target")
  target_name=$(basename "$target")
  case "$target_name" in
    -*) target_name="./$target_name" ;;
  esac
  case "$CHECKSUM_TOOL" in
    sha256sum) checksum_line=$(cd "$target_dir" && sha256sum "$target_name") ;;
    shasum) checksum_line=$(cd "$target_dir" && shasum -a 256 "$target_name") ;;
    openssl)
      checksum_output=$(openssl dgst -sha256 -r "$target")
      checksum_line="${checksum_output%% *}  $target_name"
      ;;
  esac
  digest=${checksum_line%% *}
  digest=${digest#\\}
  case "$digest" in
    *[!0-9a-fA-F]*) digest="" ;;
  esac
  if [ "${#digest}" -ne 64 ]; then
    echo "Invalid SHA-256 output from '$CHECKSUM_TOOL'." >&2
    return 1
  fi
  printf '%s\n' "$checksum_line" > "$target.sha256"
}

publish_backup() {
  mkdir "$STAGE_DIR/prior" "$STAGE_DIR/installing"
  ln "$STAGED_DUMP" "$STAGE_DIR/installing/dump"
  for suffix in .meta .sha256; do
    target="$OUTPUT_PATH$suffix"
    staged="$STAGED_DUMP$suffix"
    prior="$STAGE_DIR/prior/$suffix"
    if [ "$FORCE" -eq 1 ] && [ -f "$target" ]; then
      cp -p "$target" "$prior"
    fi
    ln "$staged" "$STAGE_DIR/installing/$suffix"
    publish_file "$staged" "$target"
  done
  # The validated dump becomes visible last, after its companion files.
  publish_file "$STAGED_DUMP" "$OUTPUT_PATH"
}

publish_file() {
  if [ -L "$2" ] || [ -d "$2" ]; then
    echo "Refusing to overwrite existing path: $2" >&2
    return 1
  fi
  if [ "$FORCE" -eq 1 ]; then
    mv -f "$1" "$2"
  else
    ln "$1" "$2"
  fi
}

restore_backup_sidecars() {
  if [ ! -d "$STAGE_DIR/installing" ] || [ "$OUTPUT_PATH" -ef "$STAGE_DIR/installing/dump" ]; then
    return 0
  fi
  for suffix in .meta .sha256; do
    target="$OUTPUT_PATH$suffix"
    prior="$STAGE_DIR/prior/$suffix"
    if [ "$target" -ef "$STAGE_DIR/installing/$suffix" ]; then
      if [ -e "$prior" ] || [ -L "$prior" ]; then
        mv -f "$prior" "$target" || return 1
      else
        rm -f "$target" || return 1
      fi
    fi
  done
}

cleanup() {
  if [ -n "$TEMP_ARCHIVE" ]; then
    MSYS_NO_PATHCONV=1 docker exec "$POSTGRES_CID" rm -f "$TEMP_ARCHIVE" >/dev/null 2>&1 || true
  fi

  remove_stage=1
  if [ -n "$STAGE_DIR" ] && ! restore_backup_sidecars; then
    echo "Could not restore previous backup sidecars. Recovery files: $STAGE_DIR" >&2
    remove_stage=0
  fi

  if [ "$APP_STOP_ATTEMPTED" -eq 1 ] && [ "$SUCCESS" -ne 1 ]; then
    services=""
    if [ "$API_WAS_RUNNING" -eq 1 ]; then
      services="$services $API_SERVICE"
    fi
    if [ "$WORKER_WAS_RUNNING" -eq 1 ]; then
      services="$services $WORKER_SERVICE"
    fi
    if [ -n "$services" ]; then
      echo "Backup failed. Restarting previously running services:$services" >&2
      if ! docker compose up -d $services >/dev/null; then
        echo "Could not restart previously running services:$services" >&2
      fi
    fi
  fi

  if [ -n "$STAGE_DIR" ] && [ "$remove_stage" -eq 1 ] && ! rm -rf "$STAGE_DIR"; then
    echo "Could not remove backup work directory: $STAGE_DIR" >&2
  fi
}

trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

validate_service_name "postgres service" "$POSTGRES_SERVICE"
validate_service_name "api service" "$API_SERVICE"
validate_service_name "worker service" "$WORKER_SERVICE"
validate_identifier "database name" "$DB_NAME"
validate_identifier "database user" "$DB_USER"

while [ $# -gt 0 ]; do
  case "$1" in
    --output)
      [ $# -ge 2 ] || {
        echo "--output requires a value." >&2
        exit 1
      }
      case "$2" in
        *'
'*)
          echo "Backup output path must not contain a line feed." >&2
          exit 1
          ;;
      esac
      OUTPUT_PATH=$2
      shift 2
      ;;
    --force)
      FORCE=1
      shift
      ;;
    --stop-app)
      STOP_APP=1
      shift
      ;;
    --help)
      usage
      exit 0
      ;;
    *)
      echo "Unknown option: $1" >&2
      usage >&2
      exit 1
      ;;
  esac
done

timestamp=$(date -u +%Y%m%dT%H%M%SZ)
if [ -z "$OUTPUT_PATH" ]; then
  OUTPUT_PATH="$REPO_ROOT/backups/trackmate_${timestamp}.dump"
else
  OUTPUT_PATH=$(resolve_path "$OUTPUT_PATH")
fi

CHECKSUM_TOOL=""
for tool in sha256sum shasum openssl; do
  if command -v "$tool" >/dev/null 2>&1; then
    CHECKSUM_TOOL=$tool
    break
  fi
done
if [ -z "$CHECKSUM_TOOL" ]; then
  echo "Backup requires sha256sum, shasum, or openssl to verify the dump checksum." >&2
  exit 1
fi

OUTPUT_DIR=$(dirname "$OUTPUT_PATH")
OUTPUT_NAME=$(basename "$OUTPUT_PATH")
mkdir -p "$OUTPUT_DIR"

# The work directory also serializes backup runs that use this output path.
work_dir="$OUTPUT_PATH.lock"
if ! mkdir "$work_dir"; then
  echo "Could not reserve backup output. Check backup work directory: $work_dir" >&2
  exit 1
fi
STAGE_DIR=$work_dir

for target in "$OUTPUT_PATH" "$OUTPUT_PATH.meta" "$OUTPUT_PATH.sha256"; do
  if [ -L "$target" ] || { [ -e "$target" ] && { [ "$FORCE" -ne 1 ] || [ ! -f "$target" ]; }; }; then
    echo "Refusing to overwrite existing path: $target" >&2
    exit 1
  fi
done

mkdir "$STAGE_DIR/new"
STAGED_DUMP="$STAGE_DIR/new/$OUTPUT_NAME"

if ! is_service_running "$POSTGRES_SERVICE"; then
  docker compose up -d --no-recreate "$POSTGRES_SERVICE" </dev/null >/dev/null
fi
wait_for_service "$POSTGRES_SERVICE" 90

POSTGRES_CID=$(container_id "$POSTGRES_SERVICE")
[ -n "$POSTGRES_CID" ] || {
  echo "Unable to locate container for service '$POSTGRES_SERVICE'." >&2
  exit 1
}

if [ "$STOP_APP" -eq 1 ]; then
  CONFIGURED_SERVICES=$(docker compose config --services) || {
    echo "Could not list Compose services for the cutover." >&2
    exit 1
  }
  API_WAS_RUNNING=$(app_was_running "$API_SERVICE")
  WORKER_WAS_RUNNING=$(app_was_running "$WORKER_SERVICE")

  services_to_stop=""
  if [ "$API_WAS_RUNNING" -eq 1 ]; then
    services_to_stop="$services_to_stop $API_SERVICE"
  fi
  if [ "$WORKER_WAS_RUNNING" -eq 1 ]; then
    services_to_stop="$services_to_stop $WORKER_SERVICE"
  fi
  if [ -n "$services_to_stop" ]; then
    echo "Stopping application services for cutover backup:$services_to_stop"
    APP_STOP_ATTEMPTED=1
    docker compose stop $services_to_stop >/dev/null
  fi
fi

echo "Creating dump: $OUTPUT_PATH"
docker exec "$POSTGRES_CID" pg_dump -U "$DB_USER" -d "$DB_NAME" -Fc </dev/null > "$STAGED_DUMP"

TEMP_ARCHIVE="/tmp/trackmate_backup_verify_$$.dump"
docker cp "$STAGED_DUMP" "$POSTGRES_CID:$TEMP_ARCHIVE"
MSYS_NO_PATHCONV=1 docker exec "$POSTGRES_CID" pg_restore --list "$TEMP_ARCHIVE" </dev/null >/dev/null
postgres_version=$(docker exec "$POSTGRES_CID" postgres --version </dev/null)

cat > "$STAGED_DUMP.meta" <<EOF
created_at_utc=$timestamp
git_commit=$(git rev-parse HEAD 2>/dev/null || echo unknown)
postgres_service=$POSTGRES_SERVICE
database_name=$DB_NAME
database_user=$DB_USER
postgres_version=$(printf '%s' "$postgres_version" | tr -d '\r')
cutover_backup=$STOP_APP
dump_file=$OUTPUT_NAME
EOF

write_checksum "$STAGED_DUMP"
publish_backup

SUCCESS=1

echo "Backup complete."
echo "Dump: $OUTPUT_PATH"
echo "Metadata: $OUTPUT_PATH.meta"
echo "Checksum: $OUTPUT_PATH.sha256"
if [ "$STOP_APP" -eq 1 ]; then
  echo "Application services remain stopped after this cutover backup."
fi
