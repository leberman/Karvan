package sources

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/leberman/karvan/internal/engine"
)

func TestSwapPaths(t *testing.T) {
	doc := `{"cwd":"/home/u/work/app","originCwd":"/home/u/work/app/sub","other":"/home/u/work/app-old","n":1,` +
		`"title":"fix \"auth\"","list":["/home/u/work/app/x",{"deep":"/home/u/work/app"}],"lastActivityAt":1763300000123}`
	got, err := swapPaths([]byte(doc), "/home/u/work/app", Placeholder, "linux")
	if err != nil {
		t.Fatal(err)
	}
	want := `{"cwd":"{{karvan:project}}","originCwd":"{{karvan:project}}/sub","other":"/home/u/work/app-old","n":1,` +
		`"title":"fix \"auth\"","list":["{{karvan:project}}/x",{"deep":"{{karvan:project}}"}],"lastActivityAt":1763300000123}`
	if string(got) != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
	back, _ := swapPaths(got, Placeholder, "/home/v/temp/app", "linux")
	if strings.Contains(string(back), "karvan") || !strings.Contains(string(back), `"originCwd":"/home/v/temp/app/sub"`) {
		t.Fatalf("%s", back)
	}
	// Windows paths are matched case-insensitively and with escaped "\".
	win := `{"cwd":"C:\\Users\\U\\App\\src","lastActivityAt":1}`
	got, _ = swapPaths([]byte(win), `c:\users\u\app`, Placeholder, "windows")
	if !strings.Contains(string(got), `"cwd":"{{karvan:project}}\\src"`) {
		t.Fatalf("%s", got)
	}
}

func TestIsDesktopApp(t *testing.T) {
	for cmd, want := range map[string]bool{
		"/usr/lib/claude-desktop/electron /usr/lib/claude-desktop/app.asar": true,
		"/opt/Claude/Claude --type=renderer":                                true,
		"claude-desktop":                                                    true,
		"/home/u/.local/bin/claude --resume":                                false,
		"claude":                                                            false,
		"/usr/bin/node /usr/lib/node_modules/@anthropic-ai/claude-code/cli.js": false,
		"vim notes-about-claude-desktop.md":                                    false,
	} {
		if got := isDesktopApp(cmd); got != want {
			t.Errorf("isDesktopApp(%q) = %v", cmd, got)
		}
	}
}

func TestActiveFromLog(t *testing.T) {
	dir := t.TempDir()
	sessions := filepath.Join(dir, "claude-code-sessions")
	log := strings.Join([]string{
		"2026-11-26 19:14:18 [info] Loaded 22 persisted sessions from " + sessions + "/acctA/orgA (8 archived deferred, 8 of them unopened; hint used)",
		"2026-12-03 20:55:05 [info] [LocalSessionManager] Session storage directory does not exist yet, skipping load: " + sessions + "/acctB/orgB",
		"2026-12-03 23:20:34 [info] Loaded 0 persisted sessions from " + filepath.Join(dir, "local-agent-mode-sessions") + "/acctC/orgC",
		"",
	}, "\n")
	if err := os.MkdirAll(filepath.Join(dir, "logs"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "logs", "main.log"), []byte(log), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := ActiveDesktopAccount(sessions); got != "acctB/orgB" {
		t.Fatalf("got %q", got)
	}
	// No log: the only account folder there is.
	sessions2 := filepath.Join(t.TempDir(), "claude-code-sessions")
	if err := os.MkdirAll(filepath.Join(sessions2, "acctZ", "orgZ"), 0o700); err != nil {
		t.Fatal(err)
	}
	if got := ActiveDesktopAccount(sessions2); got != "acctZ/orgZ" {
		t.Fatalf("got %q", got)
	}
}

func TestDesktopOtherAccount(t *testing.T) {
	root := t.TempDir()
	sessions := filepath.Join(root, "sessions")
	proj := filepath.Join(root, "app")
	trDir := filepath.Join(root, "transcripts")
	for _, d := range []string{filepath.Join(sessions, "acctB", "orgB"), proj, trDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	d := &Desktop{
		Projects:      []TranscriptProject{{PID: "p1", Path: proj, Dir: trDir}},
		Dir:           sessions,
		GOOS:          "linux",
		TranscriptsOn: true,
		AliasFile:     filepath.Join(root, "state", "desktop-aliases.json"),
		ActiveAccount: func() string { return "acctB/orgB" },
	}
	logical := "project:p1/desktop/acctA/orgA/local_x.json"
	alt := filepath.Join(sessions, "acctB", "orgB", "local_x.json")
	got, _, ok := d.Resolve(logical)
	if !ok || got != alt {
		t.Fatalf("Resolve = %q, %v", got, ok)
	}
	if err := d.WriteCheck(engine.ScanRun{}, logical, got, false); err != nil {
		t.Fatalf("WriteCheck: %v", err)
	}

	// The app's own entry with the same name is never taken over.
	native := filepath.Join(sessions, "acctB", "orgB", "local_y.json")
	if err := os.WriteFile(native, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, _, _ := d.Resolve("project:p1/desktop/acctA/orgA/local_y.json"); got == native {
		t.Fatal("took over the app's own entry")
	}

	// A fresh run (aliases from the file) scans the placed entry under its own logical path.
	entry := `{"cwd":"` + proj + `","cliSessionId":"x","lastActivityAt":1}`
	if err := os.WriteFile(alt, []byte(entry), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(trDir, "x.jsonl"), []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	d2 := *d
	d2.aliases = nil
	locals, err := d2.Scan(context.Background(), engine.ScanRun{Now: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	if len(locals) != 1 || locals[0].Logical != logical || locals[0].Path != alt {
		t.Fatalf("Scan = %+v", locals)
	}

	// Once the original account is used here, the entry is that folder's again.
	if err := os.MkdirAll(filepath.Join(sessions, "acctA", "orgA"), 0o700); err != nil {
		t.Fatal(err)
	}
	if got, _, _ := d2.Resolve(logical); got != filepath.Join(sessions, "acctA", "orgA", "local_x.json") {
		t.Fatalf("Resolve after = %q", got)
	}
	locals, _ = d2.Scan(context.Background(), engine.ScanRun{Now: time.Now()})
	if len(locals) != 1 || locals[0].Logical != "project:p1/desktop/acctB/orgB/local_x.json" {
		t.Fatalf("Scan after = %+v", locals)
	}
}
