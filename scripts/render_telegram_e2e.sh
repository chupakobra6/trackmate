#!/usr/bin/env sh
set -eu
umask 077

fail() { printf '%s\n' "$*" >&2; exit 1; }

require_id() {
  case "$2" in
    ""|0*|*[!0-9]*) fail "$1: укажи положительный числовой ID." ;;
  esac
  [ "$2" -le "$3" ] 2>/dev/null || fail "$1: ID вне допустимого диапазона."
}

require_id TRACKMATE_CHAT "${TRACKMATE_CHAT:-}" 9223372036854775807
require_id TODAY_THREAD_ID "${TODAY_THREAD_ID:-}" 2147483647
require_id ROUTINE_THREAD_ID "${ROUTINE_THREAD_ID:-}" 2147483647
require_id GOALS_THREAD_ID "${GOALS_THREAD_ID:-}" 2147483647
require_id PROGRESS_THREAD_ID "${PROGRESS_THREAD_ID:-}" 2147483647
seen=' '
for topic in "$TODAY_THREAD_ID" "$ROUTINE_THREAD_ID" "$GOALS_THREAD_ID" "$PROGRESS_THREAD_ID"; do
  case "$seen" in
    *" $topic "*) fail 'Четыре основные темы должны иметь разные ID.' ;;
  esac
  seen="$seen$topic "
done
WRONG_THREAD_ID=${WRONG_THREAD_ID-$PROGRESS_THREAD_ID}
require_id WRONG_THREAD_ID "$WRONG_THREAD_ID" 2147483647
[ "$WRONG_THREAD_ID" != "$TODAY_THREAD_ID" ] || fail 'WRONG_THREAD_ID должен указывать на другую тему.'

root=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
mkdir -p "$root/tmp"
rendered=$(mktemp -d "$root/tmp/e2e-rendered.XXXXXX")
trap 'rm -r -- "$rendered"' EXIT
trap 'exit 1' HUP INT TERM
for src in "$root"/e2e/telegram/scenarios/*.jsonl.tmpl; do
  [ -f "$src" ] || fail 'Шаблоны E2E не найдены.'
  dst="$rendered/$(basename "${src%.tmpl}")"
  sed \
    -e "s/{{CHAT}}/$TRACKMATE_CHAT/g" \
    -e "s/{{TODAY_THREAD_ID}}/$TODAY_THREAD_ID/g" \
    -e "s/{{ROUTINE_THREAD_ID}}/$ROUTINE_THREAD_ID/g" \
    -e "s/{{GOALS_THREAD_ID}}/$GOALS_THREAD_ID/g" \
    -e "s/{{PROGRESS_THREAD_ID}}/$PROGRESS_THREAD_ID/g" \
    -e "s/{{WRONG_THREAD_ID}}/$WRONG_THREAD_ID/g" \
    "$src" > "$dst"
  [ -s "$dst" ] || fail "Пустой сценарий: $(basename "$src")."
  awk '/\{\{[^{}]*\}\}/ {exit 1}' "$dst" || fail "Подстановка не завершена: $(basename "$src")."
done
printf '%s\n' "$rendered"
trap - EXIT HUP INT TERM
