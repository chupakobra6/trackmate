package scriptregression

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// Only the commands needed by these failure paths are exposed to the scripts.
// Docker is a strict fake; it records every invocation before responding.
func scriptEnv(t *testing.T, mode string) (string, []string) {
	t.Helper()
	if _, err := os.Stat("/bin/sh"); errors.Is(err, os.ErrNotExist) {
		t.Skip("maintenance scripts require /bin/sh")
	} else if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.Mkdir(bin, 0700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"dirname", "basename", "date", "mkdir", "rm", "grep", "cat", "tr", "ln", "cp", "mv", "touch", "awk", "sh"} {
		path, err := exec.LookPath(name)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(path, filepath.Join(bin, name)); err != nil {
			t.Fatal(err)
		}
	}
	apiID := strings.Repeat("1", 64)
	workerID := strings.Repeat("2", 64)
	fake := `#!/bin/sh
api_id=` + apiID + `
worker_id=` + workerID + `
case "$MODE:$1" in
  restore*:compose)
    [ "$2" = -f ] && [ "$3" = docker-compose.yml ] && [ "$4" = -f ] && [ "$5" = docker-compose.local.yml ] || {
      printf 'UNEXPECTED: restore did not select the local Compose files\n' >> "$RECEIPTS"
      exit 98
    }
    shift 5
    set -- compose "$@"
    ;;
esac
printf '%s\n' "$*" >> "$RECEIPTS"
if [ "$MODE" = restore_restart ]; then
  case "$*" in
    'compose ps --all -q api') printf '%s\n' "$api_id"; exit 0 ;;
    'compose ps --all -q worker') printf '%s\n' "$worker_id"; exit 0 ;;
    "inspect --format {{.State.Status}} $api_id") printf 'running\n'; exit 0 ;;
    "inspect --format {{.State.Status}} $worker_id") printf 'exited\n'; exit 0 ;;
    'inspect --format {{index .Config.Labels "com.docker.compose.project"}} fake-postgres') printf 'fixture\n'; exit 0 ;;
    'compose build migrate') exit 0 ;;
    'compose config --images migrate') printf 'fixture-migrate\n'; exit 0 ;;
    'image inspect --format {{.Id}} fixture-migrate') printf 'fixture-image-id\n'; exit 0 ;;
    'compose stop api worker') exit 44 ;;
    "start $api_id") exit 0 ;;
    "inspect --format {{if .State.Health}}{{.State.Health.Status}}{{else}}{{.State.Status}}{{end}} $api_id") printf 'healthy\n'; exit 0 ;;
    'exec fake-postgres psql '*"to_regclass('public.goose_db_version')"*) printf 't|f|t\n'; exit 0 ;;
    'exec fake-postgres psql '*version_id=202605280001*) printf 't\n'; exit 0 ;;
  esac
fi
case "$*" in
  'compose config --services') [ "$MODE" = config_fail ] && exit 44; printf 'postgres\napi\nworker\n'; exit 0 ;;
  'compose ps --all -q api'|'compose ps -q api') case "$MODE" in cutover_dump) exit 0 ;; cutover_ps) exit 41 ;; cutover_inspect) printf 'fake-api\n'; exit 0 ;; esac ;;
  'inspect --format {{.State.Status}} fake-api') [ "$MODE" = cutover_inspect ] && exit 41 ;;
  'compose ps --all -q worker'|'compose ps -q worker') case "$MODE" in cutover_*) printf 'fake-worker\n'; exit 0 ;; esac ;;
  'inspect --format {{.State.Status}} fake-worker') printf 'running\n'; exit 0 ;;
  'start fake-worker') [ "$MODE" = cutover_dump ] && exit 0 ;;
  'compose stop worker') case "$MODE" in cutover_*) exit 0 ;; esac ;;
  'compose up -d --no-recreate postgres') case "$MODE" in restore*) exit 0 ;; esac ;;
  'compose stop api worker') [ "$MODE" = restore ] && exit 0 ;;
  'compose ps -q postgres') printf 'fake-postgres\n'; exit 0 ;;
  'inspect --format {{.State.Status}} fake-postgres') case "$MODE" in backup|nohash|cutover_*|openssl_*|config_fail|openssl_*|config_fail) printf 'running\n'; exit 0 ;; esac ;;
  'inspect --format {{if .State.Health}}{{.State.Health.Status}}{{else}}{{.State.Status}}{{end}} fake-postgres') printf 'healthy\n'; exit 0 ;;
  'exec fake-postgres pg_dump -U postgres -d trackmate -Fc'|'compose exec -T postgres pg_dump -U postgres -d trackmate -Fc') case "$MODE" in backup|cutover_dump) printf 'partial dump'; exit 42 ;; nohash|cutover_*|openssl_*|config_fail) printf 'new dump'; exit 0 ;; esac ;;
  'cp '*" fake-postgres:/tmp/trackmate_backup_verify_"*'.dump') case "$MODE" in nohash|cutover_*|openssl_*|config_fail) exit 0 ;; esac ;;
  'exec fake-postgres pg_restore --list /tmp/trackmate_backup_verify_'*'.dump') case "$MODE" in nohash|cutover_*|openssl_*|config_fail) exit 0 ;; esac ;;
  'exec fake-postgres postgres --version') case "$MODE" in nohash|cutover_*|openssl_*|config_fail) printf 'PostgreSQL fake\n'; exit 0 ;; esac ;;
  'exec fake-postgres rm -f /tmp/trackmate_backup_verify_'*'.dump') case "$MODE" in nohash|cutover_*|openssl_*|config_fail) exit 0 ;; esac ;;
  'exec fake-postgres mkdir -m 700 /tmp/trackmate_restore_trackmate.lock') case "$MODE" in restore*) exit 0 ;; esac ;;
  'exec fake-postgres mktemp -d /tmp/trackmate_restore_trackmate.lock/stage.XXXXXXXX') case "$MODE" in restore*) printf '/tmp/trackmate_restore_trackmate.lock/stage.012345ab\n'; exit 0 ;; esac ;;
  'exec fake-postgres psql -X -U postgres -d postgres -Atq -v ON_ERROR_STOP=1 -c SELECT oid FROM pg_database WHERE datname = '\''trackmate'\') case "$MODE" in restore*) printf '100\n'; exit 0 ;; esac ;;
  'exec fake-postgres psql -X -U postgres -d postgres -Atq -v ON_ERROR_STOP=1 -c SELECT oid FROM pg_database WHERE datname = '\''trackmate_restore_012345ab_stage'\')
    case "$MODE" in
      restore|restore_restart) printf '101\n'; exit 0 ;;
      restore_path|restore_checksum) exit 0 ;;
    esac ;;
  'cp '*" fake-postgres:/tmp/trackmate_restore_trackmate.lock/stage.012345ab/archive.dump")
    case "$MODE" in
      restore|restore_restart|restore_checksum) exit 0 ;;
      restore_path) printf '%s' "$2" > "$RESTORE_SOURCE_RECEIPTS"; exit 43 ;;
    esac ;;
  'exec fake-postgres sha256sum /tmp/trackmate_restore_trackmate.lock/stage.012345ab/archive.dump') [ "$MODE" = restore_checksum ] && { printf '%064d  archive.dump\n' 0; exit 0; } ;;
  'exec fake-postgres psql -X -U postgres -d postgres -Atq -v ON_ERROR_STOP=1 -c CREATE DATABASE "trackmate_restore_012345ab_stage" TEMPLATE template0'|'exec fake-postgres psql -X -U postgres -d postgres -Atq -v ON_ERROR_STOP=1 -c DROP DATABASE "trackmate_restore_012345ab_stage"') case "$MODE" in restore|restore_restart) exit 0 ;; esac ;;
  'exec -i fake-postgres sh -c umask 077; cat > "$1.new" && mv "$1.new" "$1" sh /tmp/trackmate_restore_trackmate.lock/stage.012345ab/receipt') case "$MODE" in restore*) cat >/dev/null; exit 0 ;; esac ;;
  'exec fake-postgres pg_restore -U postgres -d trackmate_restore_012345ab_stage --single-transaction --no-owner --no-privileges /tmp/trackmate_restore_trackmate.lock/stage.012345ab/archive.dump') case "$MODE" in restore) exit 43 ;; restore_restart) exit 0 ;; esac ;;
  'exec fake-postgres rm -f /tmp/trackmate_restore_trackmate.lock/stage.012345ab/archive.dump /tmp/trackmate_restore_trackmate.lock/stage.012345ab/receipt /tmp/trackmate_restore_trackmate.lock/stage.012345ab/receipt.new'|'exec fake-postgres rmdir /tmp/trackmate_restore_trackmate.lock/stage.012345ab'|'exec fake-postgres rmdir /tmp/trackmate_restore_trackmate.lock') case "$MODE" in restore*) exit 0 ;; esac ;;
esac
printf 'UNEXPECTED: %s\n' "$*" >> "$RECEIPTS"
exit 99
`
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(fake), 0700); err != nil {
		t.Fatal(err)
	}
	if mode != "nohash" && !strings.HasPrefix(mode, "openssl_") {
		// The failing dump path only needs the hasher prerequisite, never its output.
		if err := os.WriteFile(filepath.Join(bin, "sha256sum"), []byte("#!/bin/sh\nprintf '%064d  %s\\n' 0 \"$1\"\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if strings.HasPrefix(mode, "openssl_") {
		digest := fmt.Sprintf("%x", sha256.Sum256([]byte("new dump")))
		hasher := `#!/bin/sh
printf '%s\n' "$*" >> "$HASH_RECEIPTS"
[ "$1" = dgst ] && [ "$2" = -sha256 ] && [ "$3" = -r ] && [ "$#" = 4 ] || exit 98
[ "$(cat "$4")" = 'new dump' ] || exit 99
case "$MODE" in
 openssl_fail) exit 44 ;;
 openssl_empty) exit 0 ;;
 openssl_ok) printf '%s  %s\n' 'DIGEST' "$4"; exit 0 ;;
esac
exit 97
`
		hasher = strings.ReplaceAll(hasher, "DIGEST", digest)
		if err := os.WriteFile(filepath.Join(bin, "openssl"), []byte(hasher), 0700); err != nil {
			t.Fatal(err)
		}
	}
	return dir, []string{"PATH=" + bin, "MODE=" + mode, "RECEIPTS=" + filepath.Join(dir, "receipts"), "HASH_RECEIPTS=" + filepath.Join(dir, "hash-receipts"), "LC_ALL=C"}
}

func runScript(t *testing.T, env []string, wantExit int, name string, args ...string) string {
	t.Helper()
	script := filepath.Join("..", "..", "scripts", name)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/bin/sh", append([]string{script}, args...)...)
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if (wantExit == 0 && err != nil) || (wantExit != 0 && (!errors.As(err, &exit) || exit.ExitCode() != wantExit)) {
		t.Errorf("expected exit %d: %v\n%s", wantExit, err, out)
	}
	return string(out)
}

func receipts(t *testing.T, dir string) []string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "receipts"))
	if err != nil {
		t.Fatal(err)
	}
	calls := strings.Split(strings.TrimSpace(string(b)), "\n")
	for _, call := range calls {
		if strings.HasPrefix(call, "UNEXPECTED:") {
			t.Fatalf("unexpected Docker call: %s", call)
		}
	}
	return calls
}

func TestForceBackupPreservesExistingFilesOnPartialDump(t *testing.T) {
	dir, env := scriptEnv(t, "backup")
	dump := filepath.Join(dir, "backup.dump")
	oldDump := "old dump\x00contents"
	originals := map[string]string{
		"": oldDump, ".meta": "old metadata\n",
		".sha256": fmt.Sprintf("%x  backup.dump\n", sha256.Sum256([]byte(oldDump))),
	}
	for suffix, contents := range originals {
		if err := os.WriteFile(dump+suffix, []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	out := runScript(t, env, 42, "backup_docker_db.sh", "--output", dump, "--force")
	calls := receipts(t, dir)
	if !slices.Contains(calls, "exec fake-postgres pg_dump -U postgres -d trackmate -Fc") &&
		!slices.Contains(calls, "compose exec -T postgres pg_dump -U postgres -d trackmate -Fc") {
		t.Fatalf("pg_dump was not attempted: %q\n%s", calls, out)
	}
	for suffix, contents := range originals {
		b, err := os.ReadFile(dump + suffix)
		if err != nil || string(b) != contents {
			t.Errorf("%s changed: %q, err=%v", suffix, b, err)
		}
	}
}

func TestRestoreArchiveLoadFailureCannotReplaceOriginalDatabase(t *testing.T) {
	dir, env := scriptEnv(t, "restore")
	dump := filepath.Join(dir, "backup.dump")
	if err := os.WriteFile(dump, []byte("invalid archive"), 0600); err != nil {
		t.Fatal(err)
	}
	out := runScript(t, env, 43, "restore_docker_db.sh", dump)
	calls := receipts(t, dir)
	var copied, attempted, cleanedStage bool
	for _, call := range calls {
		switch {
		case strings.HasPrefix(call, "compose stop "), strings.Contains(call, `DROP DATABASE "trackmate"`), strings.Contains(call, "ALTER DATABASE"):
			t.Errorf("failed archive reached application or original database mutation: %s", call)
		case strings.HasPrefix(call, "cp "+dump+" fake-postgres:/tmp/trackmate_restore_"):
			copied = true
		case strings.Contains(call, "pg_restore -U postgres -d trackmate_restore_012345ab_stage --single-transaction"):
			attempted = copied
		case strings.Contains(call, `DROP DATABASE "trackmate_restore_012345ab_stage"`):
			cleanedStage = attempted
		}
	}
	if !cleanedStage {
		t.Fatalf("expected copy, rejected staging restore, and cleanup in order: %q\n%s", calls, out)
	}
}

func TestRestoreRollbackRestartsOnlyPreviouslyRunningContainer(t *testing.T) {
	dir, env := scriptEnv(t, "restore_restart")
	dump := filepath.Join(dir, "backup.dump")
	if err := os.WriteFile(dump, []byte("fixture archive"), 0600); err != nil {
		t.Fatal(err)
	}
	out := runScript(t, env, 44, "restore_docker_db.sh", dump)
	if !strings.Contains(out, "Previously running application containers are ready.") {
		t.Fatalf("rollback did not confirm the prior container's readiness: %s", out)
	}
	calls := receipts(t, dir)
	apiID := strings.Repeat("1", 64)
	stop := slices.Index(calls, "compose stop api worker")
	start := slices.Index(calls, "start "+apiID)
	ready := slices.Index(calls, "inspect --format {{if .State.Health}}{{.State.Health.Status}}{{else}}{{.State.Status}}{{end}} "+apiID)
	if stop < 0 || start <= stop || ready <= start {
		t.Fatalf("expected stop, exact prior container start, and readiness in order: %q", calls)
	}
	for _, call := range calls {
		if (strings.HasPrefix(call, "start ") && call != "start "+apiID) || strings.HasPrefix(call, "compose start ") {
			t.Errorf("unexpected rollback command: %s", call)
		}
	}
}

func TestRestoreChecksumMismatchPrecedesStagingAndAppStop(t *testing.T) {
	dir, env := scriptEnv(t, "restore_checksum")
	dump := filepath.Join(dir, "backup.dump")
	for path, value := range map[string]string{dump: "candidate dump", dump + ".sha256": strings.Repeat("1", 64) + "  backup.dump\n"} {
		if err := os.WriteFile(path, []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	out := runScript(t, env, 1, "restore_docker_db.sh", dump)
	if !strings.Contains(out, "SHA-256 mismatch") {
		t.Fatalf("expected checksum diagnosis: %s", out)
	}
	for _, call := range receipts(t, dir) {
		if strings.HasPrefix(call, "compose stop ") || strings.Contains(call, "CREATE DATABASE") || strings.Contains(call, " pg_restore ") {
			t.Errorf("mismatched backup reached staging or cutover: %s", call)
		}
	}
}

func TestRestoreRejectsNoncanonicalTargetBeforeDocker(t *testing.T) {
	for _, override := range []string{
		"TRACKMATE_DB_NAME=restore_alt", "TRACKMATE_DB_USER=custom_user", "TRACKMATE_MIGRATE_SERVICE=other-migrate",
		"TRACKMATE_API_SERVICE=other-api", "TRACKMATE_WORKER_SERVICE=other-worker", "TRACKMATE_POSTGRES_SERVICE=other-postgres",
		"COMPOSE_FILE=docker-compose.production.yml",
	} {
		t.Run(override, func(t *testing.T) {
			dir, env := scriptEnv(t, "restore")
			out := runScript(t, append(env, override), 1, "restore_docker_db.sh", "unused.dump")
			if !strings.Contains(out, "Local Trackmate restore") {
				t.Errorf("expected unsupported target diagnosis: %s", out)
			}
			if _, err := os.Stat(filepath.Join(dir, "receipts")); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("unsupported target reached Docker: %v", err)
			}
		})
	}
}

func TestBackupWithoutHasherPreservesExistingFiles(t *testing.T) {
	dir, env := scriptEnv(t, "nohash")
	dump := filepath.Join(dir, "backup.dump")
	oldDump := "old dump"
	originals := map[string]string{
		"": oldDump, ".meta": "old metadata",
		".sha256": fmt.Sprintf("%x  backup.dump\n", sha256.Sum256([]byte(oldDump))),
	}
	for suffix, contents := range originals {
		if err := os.WriteFile(dump+suffix, []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	out := runScript(t, env, 1, "backup_docker_db.sh", "--output", dump, "--force")
	if !strings.Contains(out, "sha256sum") {
		t.Errorf("missing checksum prerequisite diagnostic: %s", out)
	}
	if _, err := os.Stat(filepath.Join(dir, "receipts")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("Docker was called before checksum prerequisite: %v", err)
	}
	for suffix, contents := range originals {
		b, err := os.ReadFile(dump + suffix)
		if err != nil || string(b) != contents {
			t.Errorf("%s changed: %q, err=%v", suffix, b, err)
		}
	}
}

func TestCutoverDumpFailureRestartsOnlyOriginalWorker(t *testing.T) {
	dir, env := scriptEnv(t, "cutover_dump")
	out := runScript(t, env, 42, "backup_docker_db.sh", "--output", filepath.Join(dir, "backup.dump"), "--stop-app")
	calls := receipts(t, dir)
	stop := slices.Index(calls, "compose stop worker")
	if stop < 0 || slices.Index(calls, "start fake-worker") <= stop {
		t.Fatalf("expected original worker to restart without Compose dependencies: %q\n%s", calls, out)
	}
}

func TestCutoverFailsClosedWhenAPIStateUnknown(t *testing.T) {
	for _, mode := range []string{"cutover_ps", "cutover_inspect"} {
		t.Run(mode, func(t *testing.T) {
			dir, env := scriptEnv(t, mode)
			dump := filepath.Join(dir, "backup.dump")
			out := runScript(t, env, 1, "backup_docker_db.sh", "--output", dump, "--stop-app")
			calls := receipts(t, dir)
			var attempted bool
			for _, call := range calls {
				if mode == "cutover_ps" && (call == "compose ps --all -q api" || call == "compose ps -q api") {
					attempted = true
				}
				if mode == "cutover_inspect" && call == "inspect --format {{.State.Status}} fake-api" {
					attempted = true
				}
				if strings.HasPrefix(call, "compose stop ") || strings.Contains(call, " pg_dump ") {
					t.Errorf("unknown API state reached cutover or dump: %s", call)
				}
			}
			if !attempted {
				t.Fatalf("API state failure not reached: %q\n%s", calls, out)
			}
			if _, err := os.Stat(dump); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("dump unexpectedly exists: %v", err)
			}
		})
	}
}

func TestBackupOpenSSLFailurePreservesExistingFiles(t *testing.T) {
	for _, tc := range []struct {
		mode string
		code int
	}{{"openssl_fail", 44}, {"openssl_empty", 1}} {
		t.Run(tc.mode, func(t *testing.T) {
			dir, env := scriptEnv(t, tc.mode)
			dump := filepath.Join(dir, "backup.dump")
			old := "old dump"
			originals := map[string]string{"": old, ".meta": "old metadata", ".sha256": fmt.Sprintf("%x  backup.dump\n", sha256.Sum256([]byte(old)))}
			for suffix, data := range originals {
				if err := os.WriteFile(dump+suffix, []byte(data), 0600); err != nil {
					t.Fatal(err)
				}
			}
			out := runScript(t, env, tc.code, "backup_docker_db.sh", "--output", dump, "--force")
			calls := receipts(t, dir)
			if !slices.Contains(calls, "exec fake-postgres postgres --version") {
				t.Errorf("archive verification not reached: %q\n%s", calls, out)
			}
			hashCalls, err := os.ReadFile(filepath.Join(dir, "hash-receipts"))
			if err != nil || !strings.HasPrefix(string(hashCalls), "dgst -sha256 -r ") {
				t.Errorf("openssl not reached: %q %v", hashCalls, err)
			}
			if tc.mode == "openssl_empty" && !strings.Contains(out, "Invalid SHA-256 output") {
				t.Errorf("missing invalid digest diagnostic: %s", out)
			}
			for suffix, data := range originals {
				b, err := os.ReadFile(dump + suffix)
				if err != nil || string(b) != data {
					t.Errorf("%s changed: %q %v", suffix, b, err)
				}
			}
		})
	}
}

func TestCutoverConfigFailurePrecedesAppStateAndStop(t *testing.T) {
	dir, env := scriptEnv(t, "config_fail")
	dump := filepath.Join(dir, "backup.dump")
	out := runScript(t, env, 1, "backup_docker_db.sh", "--output", dump, "--stop-app")
	calls := receipts(t, dir)
	if !slices.Contains(calls, "compose config --services") {
		t.Errorf("config was not attempted: %q", calls)
	}
	for _, call := range calls {
		if strings.Contains(call, "ps -q api") || strings.Contains(call, "ps --all -q api") || strings.Contains(call, "ps -q worker") || strings.Contains(call, "ps --all -q worker") || strings.HasPrefix(call, "compose stop ") || strings.Contains(call, " pg_dump ") {
			t.Errorf("config failure reached application state, stop or dump: %s", call)
		}
	}
	if !strings.Contains(out, "Could not list Compose services") {
		t.Errorf("missing config failure diagnostic: %s", out)
	}
	if _, err := os.Stat(dump); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("dump unexpectedly exists: %v", err)
	}
}

func TestBackupOpenSSLSuccessWritesMatchingChecksum(t *testing.T) {
	dir, env := scriptEnv(t, "openssl_ok")
	dump := filepath.Join(dir, "-backup name.dump")
	out := runScript(t, env, 0, "backup_docker_db.sh", "--output", dump)
	calls := receipts(t, dir)
	if !slices.Contains(calls, "exec fake-postgres postgres --version") {
		t.Errorf("archive verification not reached: %q", calls)
	}
	hashCalls, err := os.ReadFile(filepath.Join(dir, "hash-receipts"))
	if err != nil || !strings.HasPrefix(string(hashCalls), "dgst -sha256 -r ") {
		t.Errorf("openssl not reached: %q %v", hashCalls, err)
	}
	data, err := os.ReadFile(dump)
	if err != nil || string(data) != "new dump" {
		t.Fatalf("unexpected dump: %q %v\n%s", data, err, out)
	}
	checksum, err := os.ReadFile(dump + ".sha256")
	want := fmt.Sprintf("%x  ./-backup name.dump\n", sha256.Sum256(data))
	if err != nil || string(checksum) != want {
		t.Errorf("checksum: got %q want %q err %v", checksum, want, err)
	}
	meta, err := os.ReadFile(dump + ".meta")
	if err != nil || !strings.Contains(string(meta), "\ndump_file=-backup name.dump\n") {
		t.Errorf("metadata does not identify the exact backup: %q, %v", meta, err)
	}
}

func TestBackupRejectsLineFeedBeforeChangingExistingPaths(t *testing.T) {
	for _, name := range []string{"backup.dump\n", "backup\nname.dump"} {
		t.Run(fmt.Sprintf("%q", name), func(t *testing.T) {
			dir, env := scriptEnv(t, "openssl_ok")
			dump := filepath.Join(dir, name)
			originals := make(map[string]string)
			for _, destination := range []string{dump, strings.TrimRight(dump, "\n")} {
				for _, suffix := range []string{"", ".meta", ".sha256"} {
					path := destination + suffix
					originals[path] = "old content for " + path
					if err := os.WriteFile(path, []byte(originals[path]), 0600); err != nil {
						t.Fatal(err)
					}
				}
			}
			out := runScript(t, env, 1, "backup_docker_db.sh", "--output", dump, "--force")
			if !strings.Contains(out, "Backup output path must not contain a line feed") {
				t.Errorf("missing filename diagnostic: %s", out)
			}
			for path, want := range originals {
				data, err := os.ReadFile(path)
				if err != nil || string(data) != want {
					t.Errorf("previous file changed at %q: %v", path, err)
				}
			}
			for _, path := range []string{filepath.Join(dir, "receipts"), dump + ".lock", strings.TrimRight(dump, "\n") + ".lock"} {
				if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("unexpected maintenance action at %q: %v", path, err)
				}
			}
		})
	}
}

func TestRestoreUsesExactArchivePath(t *testing.T) {
	for _, tc := range []struct {
		name        string
		exactExists bool
		code        int
	}{{"both paths exist", true, 43}, {"only trimmed path exists", false, 1}} {
		t.Run(tc.name, func(t *testing.T) {
			dir, env := scriptEnv(t, "restore_path")
			trimmed := filepath.Join(dir, "backup name.dump")
			dump := trimmed + "\n"
			if err := os.WriteFile(trimmed, []byte("different archive"), 0600); err != nil {
				t.Fatal(err)
			}
			if tc.exactExists {
				if err := os.WriteFile(dump, []byte("specified archive"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			copiedFrom := filepath.Join(dir, "restore-source")
			env = append(env, "RESTORE_SOURCE_RECEIPTS="+copiedFrom)
			out := runScript(t, env, tc.code, "restore_docker_db.sh", dump)
			if !tc.exactExists {
				if _, err := os.Stat(filepath.Join(dir, "receipts")); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("missing archive reached Docker: %v\n%s", err, out)
				}
				return
			}
			data, err := os.ReadFile(copiedFrom)
			if err != nil || string(data) != dump {
				t.Errorf("copied from %q, want %q: %v", data, dump, err)
			}
			for _, call := range receipts(t, dir) {
				if strings.HasPrefix(call, "compose stop ") || strings.Contains(call, " pg_restore ") || strings.Contains(call, "CREATE DATABASE") || strings.Contains(call, "ALTER DATABASE") {
					t.Errorf("copy refusal reached a later step: %s", call)
				}
			}
		})
	}
}

func TestRestoreMakePreservesRelativeFilename(t *testing.T) {
	makeProgram, err := exec.LookPath("make")
	if err != nil {
		t.Skip("Make is required for the CLI integration check")
	}
	repo, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"-backup name.dump", "backup name.dump\n", "backup$archive.dump"} {
		t.Run(fmt.Sprintf("%q", name), func(t *testing.T) {
			dir, env := scriptEnv(t, "restore_path")
			dump := filepath.Join(dir, name)
			if err := os.WriteFile(dump, []byte("specified archive"), 0600); err != nil {
				t.Fatal(err)
			}
			relative, err := filepath.Rel(repo, dump)
			if err != nil {
				t.Fatal(err)
			}
			received := filepath.Join(dir, "restore-source")
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, makeProgram, "-s", "docker-db-restore", "FILE="+relative)
			cmd.Dir = repo
			cmd.Env = append(env, "RESTORE_SOURCE_RECEIPTS="+received)
			out, err := cmd.CombinedOutput()
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 2 {
				t.Errorf("expected Make to surface the simulated copy failure: %v\n%s", err, out)
			}
			data, err := os.ReadFile(received)
			if err != nil || !strings.HasSuffix(string(data), "/"+relative) {
				t.Errorf("copy received %q, want relative path %q: %v\n%s", data, relative, err, out)
			}
		})
	}
}
