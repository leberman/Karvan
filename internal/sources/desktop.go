package sources

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"

	"github.com/leberman/karvan/internal/engine"
	"github.com/leberman/karvan/internal/manifest"
	"github.com/leberman/karvan/internal/paths"
)

// Desktop syncs the Claude desktop app's Code-tab session list:
// <account>/<org>/local_<id>.json, one small file per session that points
// at the Claude Code transcript (cliSessionId) and the folder (cwd).
// Rules (docs/sync-engine.md, 8-2, 9-4 and open question 1):
//   - an entry travels if its cwd is inside a configured project and its
//     conversation travels too;
//   - every JSON string equal to or under the project path is replaced
//     with a placeholder, and back with each machine's own path;
//   - an existing entry is changed only while the app is closed (it would
//     write its own copy over ours); new entries are written any time;
//   - an entry is written where the app was used with that account (the
//     <account>/<org> folder exists) and the conversation is present;
//   - when that folder does not exist here (the other machine is signed in
//     to another account), the entry goes to the account the app uses now,
//     and is remembered so it keeps its own logical path (aliases).
type Desktop struct {
	Projects      []TranscriptProject
	Dir           string // ~/.config/Claude/claude-code-sessions
	GOOS          string
	TranscriptsOn bool
	HistoryDays   int
	// AppRunning reports whether the desktop app is open; nil = detect.
	AppRunning func() (bool, error)
	// AliasFile records entries placed in another account's folder
	// (path -> logical); "" = no fallback placement.
	AliasFile string
	// ActiveAccount returns "<account>/<org>" of the app's signed-in
	// account, "" if unknown; nil = detect from the app's log.
	ActiveAccount func() string

	aliases map[string]string
	planned bool            // Plan ran: new places may be recorded
	claimed map[string]bool // "<account>/<org>/local_<id>.json" this run knows
}

// Name implements engine.Source.
func (d *Desktop) Name() string { return "desktop app sessions" }

func (d *Desktop) split(logical string) (*TranscriptProject, string, bool) {
	pidPart, rest, ok := strings.Cut(logical, "/desktop/")
	if !ok || !strings.HasPrefix(pidPart, "project:") {
		return nil, "", false
	}
	pid := strings.TrimPrefix(pidPart, "project:")
	parts := strings.Split(rest, "/")
	if len(parts) != 3 || !strings.HasPrefix(parts[2], "local_") || !strings.HasSuffix(parts[2], ".json") || !validRel(rest) {
		return nil, "", false
	}
	for i := range d.Projects {
		if d.Projects[i].PID == pid {
			return &d.Projects[i], rest, true
		}
	}
	return nil, "", false
}

// Owns implements engine.Source.
func (d *Desktop) Owns(logical string) bool { _, _, ok := d.split(logical); return ok }

// Resolve implements engine.Source.
func (d *Desktop) Resolve(logical string) (string, string, bool) {
	_, rest, ok := d.split(logical)
	if !ok {
		return "", "", false
	}
	own := filepath.Join(d.Dir, filepath.FromSlash(rest))
	if d.AliasFile == "" || isDir(filepath.Dir(own)) {
		return own, manifest.KindDesktop, true
	}
	aliases := d.loadAliases()
	for _, path := range sortedKeys(aliases) {
		if aliases[path] == logical {
			return path, manifest.KindDesktop, true // placed before: one logical, one file
		}
	}
	if !d.planned {
		return own, manifest.KindDesktop, true // a new place waits for Plan
	}
	active := d.activeAccount()
	if active == "" {
		return own, manifest.KindDesktop, true // WriteCheck defers it
	}
	altRest := active + "/" + rest[strings.LastIndex(rest, "/")+1:]
	alt := filepath.Join(d.Dir, filepath.FromSlash(altRest))
	switch {
	case !isDir(filepath.Dir(alt)):
		// The app has not created the folder yet: WriteCheck defers it.
	case d.claimed[altRest]:
		// An entry of that account names the same file: it is that entry's.
	case aliases[alt] != "":
		// Another logical path was placed there.
	default:
		if _, err := os.Lstat(alt); errors.Is(err, os.ErrNotExist) {
			aliases[alt] = logical
			d.saveAliases()
			return alt, manifest.KindDesktop, true
		}
		// The app's own entry: never taken over.
	}
	return own, manifest.KindDesktop, true
}

// Plan implements engine.Planner: an entry this run knows by its own account
// keeps that file, so an entry of another account is never placed there, and
// a place recorded before is given up.
func (d *Desktop) Plan(logicals []string) {
	d.planned = true
	d.claimed = map[string]bool{}
	for _, l := range logicals {
		if _, rest, ok := d.split(l); ok {
			d.claimed[rest] = true
		}
	}
	if d.AliasFile == "" {
		return
	}
	aliases := d.loadAliases()
	changed := false
	for path := range aliases {
		if rel, err := filepath.Rel(d.Dir, path); err == nil && d.claimed[filepath.ToSlash(rel)] {
			delete(aliases, path)
			changed = true
		}
	}
	if changed {
		d.saveAliases()
	}
}

// aliasHolds reports whether an alias for logical still applies: its own
// account folder is still missing on this machine.
func (d *Desktop) aliasHolds(logical string) bool {
	_, rest, ok := d.split(logical)
	if !ok {
		return false
	}
	return !isDir(filepath.Dir(filepath.Join(d.Dir, filepath.FromSlash(rest))))
}

// Deleted implements engine.Deleter: an entry's file disappears when its
// session is deleted in the app, and that deletion travels like a plain
// file's. It is not one when the entry's account folder is gone (the app's
// data for that account was removed, not the session) or when a file of the
// same session is in another account folder (the entry moved there, see Plan
// and Resolve).
func (d *Desktop) Deleted(logical, path string) bool {
	if _, _, ok := d.split(logical); !ok || !isDir(filepath.Dir(path)) {
		return false
	}
	same, err := filepath.Glob(filepath.Join(d.Dir, "*", "*", filepath.Base(path)))
	return err == nil && len(same) == 0
}

func isDir(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && fi.IsDir()
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func (d *Desktop) activeAccount() string {
	if d.ActiveAccount != nil {
		return d.ActiveAccount()
	}
	return ActiveDesktopAccount(d.Dir, d.goos())
}

func (d *Desktop) loadAliases() map[string]string {
	if d.aliases != nil {
		return d.aliases
	}
	d.aliases = map[string]string{}
	if d.AliasFile != "" {
		if b, err := os.ReadFile(d.AliasFile); err == nil {
			_ = json.Unmarshal(b, &d.aliases)
		}
	}
	return d.aliases
}

func (d *Desktop) saveAliases() {
	b, err := json.MarshalIndent(d.aliases, "", "  ")
	if err != nil {
		return
	}
	_ = os.MkdirAll(filepath.Dir(d.AliasFile), 0o700)
	tmp := d.AliasFile + ".tmp"
	if os.WriteFile(tmp, b, 0o600) == nil {
		_ = os.Rename(tmp, d.AliasFile)
	}
}

// ActiveDesktopAccount returns "<account>/<org>" of the account the desktop
// app last loaded its Code-tab sessions for, read from the app's main.log;
// if the log says nothing, the only account folder in dir; otherwise "".
func ActiveDesktopAccount(dir, goos string) string {
	data := filepath.Dir(dir)
	logs := []string{filepath.Join(data, "logs", "main.log")}
	if goos == "darwin" {
		// ~/Library/Application Support/Claude -> ~/Library/Logs/Claude
		logs = append(logs, filepath.Join(filepath.Dir(filepath.Dir(data)), "Logs", filepath.Base(data), "main.log"))
	}
	for _, l := range logs {
		if a := activeFromLog(l, dir, goos); a != "" {
			return a
		}
	}
	found, _ := filepath.Glob(filepath.Join(dir, "*", "*"))
	var dirs []string
	for _, f := range found {
		if isDir(f) {
			dirs = append(dirs, f)
		}
	}
	if len(dirs) == 1 {
		rel, _ := filepath.Rel(dir, dirs[0])
		return filepath.ToSlash(rel)
	}
	return ""
}

// activeLogTail is how much of the end of main.log is read; the app logs the
// session folder each time it starts.
const activeLogTail = 4 << 20

func activeFromLog(logFile, dir, goos string) string {
	f, err := os.Open(logFile)
	if err != nil {
		return ""
	}
	defer f.Close()
	if fi, err := f.Stat(); err == nil && fi.Size() > activeLogTail {
		_, _ = f.Seek(fi.Size()-activeLogTail, io.SeekStart)
	}
	b, _ := io.ReadAll(f)
	marker := logFold(logSlashes(dir, goos), goos) + "/"
	last := ""
	for _, line := range strings.Split(string(b), "\n") {
		if !strings.Contains(line, "persisted sessions from ") && !strings.Contains(line, "Session storage directory") {
			continue
		}
		line = logSlashes(line, goos)
		i := strings.Index(logFold(line, goos), marker)
		if i < 0 {
			continue
		}
		parts := strings.SplitN(line[i+len(marker):], "/", 3)
		if len(parts) < 2 {
			continue
		}
		org := strings.FieldsFunc(parts[1], func(r rune) bool { return strings.ContainsRune(" \t\r\"',)", r) })
		if len(org) == 0 || !validRel(parts[0]+"/"+org[0]) {
			continue
		}
		last = parts[0] + "/" + org[0]
	}
	return last
}

// logSlashes gives a path, or a log line holding one, "/" separators on
// Windows, where the log may also write each \ escaped as \\.
func logSlashes(s, goos string) string {
	if goos != "windows" {
		return s
	}
	return strings.ReplaceAll(strings.ReplaceAll(s, `\\`, `/`), `\`, `/`)
}

// logFold ignores case where the file system does. It maps ASCII only, so
// byte offsets stay the same.
func logFold(s, goos string) string {
	if goos != "windows" && goos != "darwin" {
		return s
	}
	return strings.Map(func(r rune) rune {
		if 'A' <= r && r <= 'Z' {
			return r + 'a' - 'A'
		}
		return r
	}, s)
}

type desktopFields struct {
	CWD            string          `json:"cwd"`
	CLISessionID   string          `json:"cliSessionId"`
	LastActivityAt json.RawMessage `json:"lastActivityAt"`
}

// ErrUnknownDesktopFormat means an entry lacks the fields Karvan relies on.
var ErrUnknownDesktopFormat = errors.New("desktop app session file in an unknown format: left alone (the app may have changed it; update Karvan)")

func parseDesktop(b []byte) (desktopFields, error) {
	var f desktopFields
	if err := json.Unmarshal(b, &f); err != nil {
		return f, ErrUnknownDesktopFormat
	}
	if f.CWD == "" || f.CLISessionID == "" || len(f.LastActivityAt) == 0 {
		return f, ErrUnknownDesktopFormat
	}
	return f, nil
}

func (d *Desktop) projectFor(cwd string) *TranscriptProject {
	for i := range d.Projects {
		if paths.HasPathPrefix(d.goos(), cwd, d.Projects[i].Path) {
			return &d.Projects[i]
		}
	}
	return nil
}

func (d *Desktop) goos() string {
	if d.GOOS == "" {
		return runtime.GOOS
	}
	return d.GOOS
}

// Scan implements engine.Source.
func (d *Desktop) Scan(_ context.Context, run engine.ScanRun) ([]engine.Local, error) {
	if !d.TranscriptsOn {
		return nil, nil
	}
	files, err := filepath.Glob(filepath.Join(d.Dir, "*", "*", "local_*.json"))
	if err != nil {
		return nil, err
	}
	var out []engine.Local
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		fields, err := parseDesktop(b)
		if err != nil {
			continue
		}
		p := d.projectFor(fields.CWD)
		if p == nil {
			continue // not a configured project
		}
		tr := filepath.Join(p.Dir, fields.CLISessionID+".jsonl")
		ti, err := os.Stat(tr)
		if err != nil {
			continue // its conversation does not travel
		}
		rel, _ := filepath.Rel(d.Dir, f)
		logical := "project:" + p.PID + "/desktop/" + filepath.ToSlash(rel)
		if orig, ok := d.loadAliases()[f]; ok && d.aliasHolds(orig) {
			logical = orig // placed here for another account: keep its own path
		}
		window := d.HistoryDays
		if window == 0 {
			window = 7
		}
		out = append(out, engine.Local{
			Logical:    logical,
			Kind:       manifest.KindDesktop,
			Path:       f,
			OutOfScope: run.Now.Sub(ti.ModTime()).Hours() > float64(window*24),
		})
	}
	return out, nil
}

// Normalize implements engine.Source.
func (d *Desktop) Normalize(logical string, raw []byte) ([]byte, error) {
	p, _, ok := d.split(logical)
	if !ok {
		return raw, nil
	}
	if _, err := parseDesktop(raw); err != nil {
		return nil, err
	}
	return swapPaths(raw, p.Path, Placeholder, d.goos())
}

// Denormalize implements engine.Source.
func (d *Desktop) Denormalize(logical string, content []byte) ([]byte, error) {
	p, _, ok := d.split(logical)
	if !ok {
		return content, nil
	}
	return swapPaths(content, Placeholder, p.Path, d.goos())
}

// swapPaths rewrites every JSON string value that equals from or lies under
// it, keeping every other byte of the document as it was.
func swapPaths(doc []byte, from, to, goos string) ([]byte, error) {
	var out bytes.Buffer
	out.Grow(len(doc))
	for i := 0; i < len(doc); {
		if doc[i] != '"' {
			out.WriteByte(doc[i])
			i++
			continue
		}
		j := i + 1
		for j < len(doc) && doc[j] != '"' {
			if doc[j] == '\\' {
				j++
			}
			j++
		}
		if j >= len(doc) {
			return nil, ErrUnknownDesktopFormat
		}
		lit := doc[i : j+1]
		i = j + 1
		var s string
		if json.Unmarshal(lit, &s) == nil {
			if r, ok := swapOne(s, from, to, goos); ok {
				out.WriteByte('"')
				out.Write(jsonString(r))
				out.WriteByte('"')
				continue
			}
		}
		out.Write(lit)
	}
	if !json.Valid(out.Bytes()) {
		return nil, ErrUnknownDesktopFormat
	}
	return out.Bytes(), nil
}

func swapOne(s, from, to, goos string) (string, bool) {
	if s == from {
		return to, true
	}
	if from == Placeholder {
		if strings.HasPrefix(s, from+"/") {
			return to + s[len(from):], true
		}
		return "", false
	}
	if !paths.IsAbs(goos, s) || !paths.HasPathPrefix(goos, s, from) {
		return "", false
	}
	return to + s[len(from):], true
}

// WriteCheck implements engine.Source.
func (d *Desktop) WriteCheck(_ engine.ScanRun, logical, path string, exists bool) error {
	if !exists {
		if _, err := os.Stat(filepath.Dir(path)); err != nil {
			return fmt.Errorf("%w: the desktop app has not been used with this account on this machine", engine.ErrDefer)
		}
		return nil
	}
	running, err := d.appRunning()
	if err != nil || running {
		return fmt.Errorf("%w: the Claude desktop app is open; quit it with Ctrl+Q and open it again, then look in the Code tab, to see sessions from your other machines", engine.ErrDefer)
	}
	return nil
}

func (d *Desktop) appRunning() (bool, error) {
	if d.AppRunning != nil {
		return d.AppRunning()
	}
	return DesktopAppRunning()
}

// DesktopAppRunning looks for the Claude desktop app among running processes.
// Unknown platforms report "running" so nothing is overwritten by mistake.
func DesktopAppRunning() (bool, error) {
	if runtime.GOOS != "linux" {
		return true, nil
	}
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return true, err
	}
	for _, e := range entries {
		if e.Name()[0] < '0' || e.Name()[0] > '9' {
			continue
		}
		cmd, err := os.ReadFile(filepath.Join("/proc", e.Name(), "cmdline"))
		if err != nil || len(cmd) == 0 {
			continue
		}
		if isDesktopApp(string(bytes.ReplaceAll(cmd, []byte{0}, []byte{' '}))) {
			return true, nil
		}
	}
	return false, nil
}

// isDesktopApp recognizes the desktop app's command line, but not the
// `claude` command-line tool (Claude Code).
func isDesktopApp(cmdline string) bool {
	first := strings.Fields(cmdline)
	if len(first) == 0 {
		return false
	}
	exe := filepath.Base(first[0])
	lower := strings.ToLower(cmdline)
	switch {
	case exe == "claude": // Claude Code itself
		return false
	case exe == "Claude", exe == "claude-desktop", strings.Contains(lower, "/claude-desktop/"),
		strings.Contains(lower, "claude-desktop.asar"), strings.Contains(cmdline, "/Claude.app/"):
		return true
	}
	return false
}
