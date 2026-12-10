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
	if got := ActiveDesktopAccount(sessions, "linux"); got != "acctB/orgB" {
		t.Fatalf("got %q", got)
	}
	// No log: the only account folder there is.
	sessions2 := filepath.Join(t.TempDir(), "claude-code-sessions")
	if err := os.MkdirAll(filepath.Join(sessions2, "acctZ", "orgZ"), 0o700); err != nil {
		t.Fatal(err)
	}
	if got := ActiveDesktopAccount(sessions2, "linux"); got != "acctZ/orgZ" {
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
	if got, _, _ := d.Resolve(logical); got == alt {
		t.Fatal("placed before Plan saw the run's paths")
	}
	d.Plan([]string{logical})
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

// otherAccountFixture: this machine has acctB/orgB only; the app uses it.
func otherAccountFixture(t *testing.T) (*Desktop, string) {
	t.Helper()
	root := t.TempDir()
	sessions := filepath.Join(root, "sessions")
	for _, dir := range []string{filepath.Join(sessions, "acctB", "orgB"), filepath.Join(sessions, "acctC", "orgC")} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	active := "acctB/orgB"
	d := &Desktop{
		Projects:      []TranscriptProject{{PID: "p1", Path: filepath.Join(root, "app"), Dir: filepath.Join(root, "tr")}},
		Dir:           sessions,
		GOOS:          "linux",
		TranscriptsOn: true,
		AliasFile:     filepath.Join(root, "state", "desktop-aliases.json"),
	}
	d.ActiveAccount = func() string { return active }
	return d, sessions
}

func TestDesktopAliasNotOverNativeEntry(t *testing.T) {
	d, sessions := otherAccountFixture(t)
	other := "project:p1/desktop/acctA/orgA/local_x.json"
	native := "project:p1/desktop/acctB/orgB/local_x.json"
	file := filepath.Join(sessions, "acctB", "orgB", "local_x.json")

	// Both arrive in one run (the same session copied between accounts on
	// the other machine): the file is the native entry's, whatever the order.
	d.Plan([]string{other, native})
	if got, _, _ := d.Resolve(other); got == file {
		t.Fatal("other account's entry placed over the native one")
	}
	if got, _, _ := d.Resolve(native); got != file {
		t.Fatalf("native Resolve = %q", got)
	}

	// An alias recorded before the native entry arrived is given up.
	d2, sessions2 := otherAccountFixture(t)
	d2.Plan([]string{other})
	file2 := filepath.Join(sessions2, "acctB", "orgB", "local_x.json")
	if got, _, _ := d2.Resolve(other); got != file2 {
		t.Fatalf("Resolve = %q", got)
	}
	d3 := *d2
	d3.aliases, d3.planned = nil, false
	d3.Plan([]string{other, native})
	if got, _, _ := d3.Resolve(other); got == file2 {
		t.Fatal("alias kept after the native entry arrived")
	}
	b, err := os.ReadFile(d3.AliasFile)
	if err != nil || strings.Contains(string(b), "local_x") {
		t.Fatalf("alias file = %q, %v", b, err)
	}
}

func TestDesktopAliasStaysWhenAccountChanges(t *testing.T) {
	d, sessions := otherAccountFixture(t)
	logical := "project:p1/desktop/acctA/orgA/local_x.json"
	d.Plan([]string{logical})
	first, _, _ := d.Resolve(logical)
	if first != filepath.Join(sessions, "acctB", "orgB", "local_x.json") {
		t.Fatalf("Resolve = %q", first)
	}
	// The app now uses acctC: the entry stays where it was placed, so one
	// logical path never names two files.
	d2 := *d
	d2.aliases, d2.planned = nil, false
	d2.ActiveAccount = func() string { return "acctC/orgC" }
	d2.Plan([]string{logical})
	if got, _, _ := d2.Resolve(logical); got != first {
		t.Fatalf("Resolve after the switch = %q, want %q", got, first)
	}
	if n := len(d2.loadAliases()); n != 1 {
		t.Fatalf("%d aliases", n)
	}
}

func TestDesktopAliasNeedsActiveFolder(t *testing.T) {
	d, sessions := otherAccountFixture(t)
	d.ActiveAccount = func() string { return "acctD/orgD" } // "does not exist yet"
	logical := "project:p1/desktop/acctA/orgA/local_x.json"
	d.Plan([]string{logical})
	got, _, _ := d.Resolve(logical)
	if got != filepath.Join(sessions, "acctA", "orgA", "local_x.json") {
		t.Fatalf("Resolve = %q", got)
	}
	if len(d.loadAliases()) != 0 {
		t.Fatal("alias recorded for a folder the app has not made")
	}
	d.ActiveAccount = func() string { return "" }
	if got, _, _ := d.Resolve(logical); got != filepath.Join(sessions, "acctA", "orgA", "local_x.json") {
		t.Fatalf("Resolve with no active account = %q", got)
	}
}

func TestActiveDesktopAccountFallbacks(t *testing.T) {
	// No log and no account folder, or two folders: unknown.
	sessions := filepath.Join(t.TempDir(), "claude-code-sessions")
	if got := ActiveDesktopAccount(sessions, "linux"); got != "" {
		t.Fatalf("no folders: %q", got)
	}
	for _, a := range []string{"acctA/orgA", "acctB/orgB"} {
		if err := os.MkdirAll(filepath.Join(sessions, filepath.FromSlash(a)), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if got := ActiveDesktopAccount(sessions, "linux"); got != "" {
		t.Fatalf("two folders: %q", got)
	}
	// A file in place of a folder is not an account.
	sessions2 := filepath.Join(t.TempDir(), "claude-code-sessions")
	if err := os.MkdirAll(filepath.Join(sessions2, "acctA"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sessions2, "acctA", "x"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := ActiveDesktopAccount(sessions2, "linux"); got != "" {
		t.Fatalf("file: %q", got)
	}
}

func writeLog(t *testing.T, file, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestActiveFromLogWindows(t *testing.T) {
	dir := `C:\Users\U\AppData\Roaming\Claude\claude-code-sessions`
	logFile := filepath.Join(t.TempDir(), "main.log")
	writeLog(t, logFile, strings.Join([]string{
		`[info] Loaded 3 persisted sessions from c:\users\u\appdata\roaming\claude\claude-code-sessions\acctA\orgA (hint used)`,
		`[info] Loaded 1 persisted sessions from "C:\\Users\\U\\AppData\\Roaming\\Claude\\claude-code-sessions\\acctB\\orgB"`,
		"",
	}, "\r\n"))
	if got := activeFromLog(logFile, dir, "windows"); got != "acctB/orgB" {
		t.Fatalf("got %q", got)
	}
	if got := activeFromLog(logFile, dir, "linux"); got != "" {
		t.Fatalf("linux rules on a Windows log: %q", got)
	}
}

func TestActiveDesktopAccountMacLog(t *testing.T) {
	home := t.TempDir()
	sessions := filepath.Join(home, "Library", "Application Support", "Claude", "claude-code-sessions")
	writeLog(t, filepath.Join(home, "Library", "Logs", "Claude", "main.log"),
		"[info] Loaded 2 persisted sessions from "+sessions+"/acctM/orgM\n")
	if got := ActiveDesktopAccount(sessions, "darwin"); got != "acctM/orgM" {
		t.Fatalf("got %q", got)
	}
}

func TestActiveFromLogReadsTheTail(t *testing.T) {
	sessions := filepath.Join(t.TempDir(), "claude-code-sessions")
	logFile := filepath.Join(t.TempDir(), "main.log")
	head := "[info] Loaded 1 persisted sessions from " + sessions + "/acctOld/orgOld\n"
	pad := strings.Repeat("[info] something else\n", activeLogTail/22+1)
	tail := "[info] Loaded 1 persisted sessions from " + sessions + "/acctNew/orgNew\n"
	writeLog(t, logFile, head+pad+tail)
	if got := activeFromLog(logFile, sessions, "linux"); got != "acctNew/orgNew" {
		t.Fatalf("got %q", got)
	}
	// The only matching line is before the tail: unknown.
	writeLog(t, logFile, head+pad)
	if got := activeFromLog(logFile, sessions, "linux"); got != "" {
		t.Fatalf("read past the tail: %q", got)
	}
}

func TestDesktopDeleted(t *testing.T) {
	d, sessions := otherAccountFixture(t)
	logical := "project:p1/desktop/acctB/orgB/local_x.json"
	path := filepath.Join(sessions, "acctB", "orgB", "local_x.json")
	if !d.Deleted(logical, path) {
		t.Fatal("a deleted session was not reported")
	}
	// The account folder is gone: the account's data was removed, not the session.
	if d.Deleted("project:p1/desktop/acctA/orgA/local_y.json", filepath.Join(sessions, "acctA", "orgA", "local_y.json")) {
		t.Fatal("reported a deletion for a missing account folder")
	}
	// Not an entry of a configured project.
	if d.Deleted("project:p9/desktop/acctB/orgB/local_x.json", path) {
		t.Fatal("reported a deletion for an unknown project")
	}
	// The same session is in another account folder: it moved.
	if err := os.WriteFile(filepath.Join(sessions, "acctC", "orgC", "local_x.json"), []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if d.Deleted(logical, path) {
		t.Fatal("reported a moved session as deleted")
	}
}
