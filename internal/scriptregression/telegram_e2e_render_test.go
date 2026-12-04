package scriptregression

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestTelegramE2ERenderKeepsGoodOutputOnFailure(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	write := func(name string, body []byte) {
		t.Helper()
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, body, 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"Makefile", "scripts/render_telegram_e2e.sh"} {
		body, err := os.ReadFile(filepath.Join("..", "..", name))
		if err != nil {
			t.Fatal(err)
		}
		write(name, body)
	}
	const template = "e2e/telegram/scenarios/02-today-create-task.jsonl.tmpl"
	write(template, []byte(`{"action":"select_chat","chat":"{{CHAT}}","message_thread_id":{{TODAY_THREAD_ID}}}`+"\n"))
	render := func(overrides ...string) (string, error) {
		cmd := exec.Command("make", "-s", "e2e-render")
		cmd.Dir = root
		cmd.Env = append([]string{
			"PATH=" + os.Getenv("PATH"), "TRACKMATE_CHAT=1000000001", "TODAY_THREAD_ID=31",
			"ROUTINE_THREAD_ID=32", "GOALS_THREAD_ID=33", "PROGRESS_THREAD_ID=34",
		}, overrides...)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			t.Log(stderr.String())
		}
		return strings.TrimSpace(string(out)), err
	}
	dir, err := render()
	if err != nil || filepath.Dir(dir) != filepath.Join(root, "tmp") {
		t.Fatalf("render path=%q, err=%v", dir, err)
	}
	good := filepath.Join(dir, "02-today-create-task.jsonl")
	want := `{"action":"select_chat","chat":"1000000001","message_thread_id":31}` + "\n"
	assertGood := func(t *testing.T) {
		t.Helper()
		body, err := os.ReadFile(good)
		if err != nil || string(body) != want {
			t.Fatalf("previous output changed: %q, err=%v", body, err)
		}
		paths, err := filepath.Glob(filepath.Join(root, "tmp", "e2e-rendered.*"))
		if err != nil || len(paths) != 1 || paths[0] != dir {
			t.Fatalf("unexpected rendered directories: %v, err=%v", paths, err)
		}
	}
	assertGood(t)
	for _, input := range []string{"TODAY_THREAD_ID=", "TRACKMATE_CHAT=&", "ROUTINE_THREAD_ID=31"} {
		out, err := render(input)
		if err == nil || out != "" {
			t.Fatalf("%s: expected failure with no path, got %q, err=%v", input, out, err)
		}
		assertGood(t)
	}
	write("e2e/telegram/scenarios/99-unresolved.jsonl.tmpl", []byte("{{UNKNOWN}}\n"))
	out, err := render()
	if err == nil || out != "" {
		t.Fatalf("partial render: expected failure with no path, got %q, err=%v", out, err)
	}
	assertGood(t)
}
