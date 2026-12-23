// The shim is the child process that makes one agent that is not a Claude
// Code session look like one to every Claude Code session on the machine.
//
// Claude Code's ListAgents lists a registry entry <config>/sessions/<pid>.json
// only while that PID is alive with the recorded start token, and its
// SendMessage refuses to write unless the process listening on the socket is
// that same PID (checked with SO_PEERCRED). One process can therefore stand
// for exactly one agent, which is why each agent gets its own shim rather
// than its owner registering many entries itself.
//
// The shim binds a socket, writes the registry entry, and reports every frame
// it receives as a JSON line on stdout. Its owner (a Pool) sends it state
// lines on stdin (the agent's status, start time and Remote Control id, and the
// accounts to register in), which it copies into the registry entry so ListAgents shows them. Claude
// Code lists a Remote Control session only once when a registry entry
// carries its id, so a shim with one stands in for that session's Remote
// Control row. It exits, removing both files, when its stdin closes (the
// owner went away) or on SIGTERM, SIGINT or SIGHUP.

package shim

import (
	"bufio"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	ccsock "github.com/PeterSR/claude-code-socket-transport"
)

// shimEvent is one line on the shim's stdout, read by Pool.
type shimEvent struct {
	T         string `json:"t"` // ready | msg | receipt
	Addr      string `json:"addr,omitempty"`
	From      string `json:"from,omitempty"`
	Text      string `json:"text,omitempty"`
	Status    string `json:"status,omitempty"`
	OrigMsgID string `json:"origMsgId,omitempty"`
	Reason    string `json:"reason,omitempty"`
}

// stateLine is a line a Pool sends a shim on its stdin.
type stateLine struct {
	T       string `json:"t"`                 // state
	Status  string `json:"status,omitempty"`  // busy | idle | shell | waiting
	Started int64  `json:"started,omitempty"` // unix ms the agent started
	Bridge  string `json:"bridge,omitempty"`  // the agent's Remote Control id
	// Dirs are the config directories to register in from now on; none means
	// those the shim was started with.
	Dirs []string `json:"dirs,omitempty"`
}

func (a stateLine) same(b stateLine) bool {
	return a.T == b.T && a.Status == b.Status && a.Started == b.Started && a.Bridge == b.Bridge &&
		slices.Equal(a.Dirs, b.Dirs)
}

// ValidBridge reports whether s is a well-formed Remote Control id, the
// "session_" value Claude Code writes as bridgeSessionId in a registry entry.
// A shim never writes any other value: a Spec.Bridge that fails this check is
// treated as no Remote Control id at all, so callers of Pool need not check it
// themselves. It is exported for code that reads bridgeSessionId out of
// registry entries (ccsock.Session.Raw) and wants the same rule applied there.
func ValidBridge(s string) bool {
	rest, ok := strings.CutPrefix(s, "session_")
	if !ok || rest == "" || len(rest) > 64 {
		return false
	}
	for _, c := range rest {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9') {
			return false
		}
	}
	return true
}

// shownStatus keeps the status to values Claude Code itself writes.
func shownStatus(s string) string {
	switch s {
	case "busy", "idle", "shell", "waiting":
		return s
	}
	return "idle"
}

// stopSignals end a shim. Each one runs the same cleanup as stdin closing.
var stopSignals = []os.Signal{syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP}

// Run is the shim process's main: a program that runs shims for a Pool
// calls it when started with the arguments its Options.Args builds. name is
// the agent's name shown in ListAgents; cwd is the working directory shown
// next to it. It returns, having removed its registry entry and socket, when
// stdin closes or on SIGTERM, SIGINT or SIGHUP.
//
// Run is meant to be the whole of the process: it changes process-wide
// signal handling while it runs and restores it when it returns.
func Run(name, cwd string, stdin io.Reader, stdout io.Writer) error {
	if name == "" {
		return errors.New("shim: a name is required")
	}
	// Catch the stop signals before anything is created, so one that arrives
	// while the socket or the registry entry is being set up still leads to
	// the cleanup below instead of killing the process and leaving an entry
	// behind that ListAgents would show until the PID is gone.
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, stopSignals...)
	defer signal.Stop(sig)
	// A write to an owner that has gone must fail with an error, not kill the
	// shim before it has removed its entry.
	if !signal.Ignored(syscall.SIGPIPE) {
		signal.Ignore(syscall.SIGPIPE)
		defer signal.Reset(syscall.SIGPIPE)
	}

	var mu sync.Mutex
	enc := json.NewEncoder(stdout)
	enc.SetEscapeHTML(false) // keep a 1 MiB frame close to 1 MiB on the pipe
	emit := func(e shimEvent) {
		mu.Lock()
		defer mu.Unlock()
		_ = enc.Encode(e)
	}

	in, err := ccsock.Listen(ccsock.InboxConfig{
		OnMessage: func(text, from string) { emit(shimEvent{T: "msg", From: from, Text: text}) },
		OnReceipt: func(r ccsock.Receipt) {
			emit(shimEvent{T: "receipt", Status: string(r.Status), OrigMsgID: r.OrigMsgID, From: r.From, Reason: r.Reason})
		},
	})
	if err != nil {
		return err
	}
	defer in.Close()

	reg, err := newRegistry(name, cwd, in.Path())
	if err != nil {
		return err
	}
	// states carries the owner's state lines; it is closed when stdin is.
	states := make(chan stateLine, 1)
	go func() {
		defer close(states)
		sc := bufio.NewScanner(stdin)
		for sc.Scan() {
			var st stateLine
			if json.Unmarshal(sc.Bytes(), &st) != nil || st.T != "state" {
				continue
			}
			states <- st
		}
	}()
	// The owner sends the agent's state first. Take it before the entry is
	// first written, so ListAgents never shows the shim with a made-up state
	// beside the Remote Control row it is to replace.
	select {
	case st, ok := <-states:
		if !ok {
			return nil // the owner went away
		}
		reg.apply(st)
	case <-sig:
		return nil
	case <-time.After(time.Second):
	}
	defer reg.remove()
	if err := reg.write(); err != nil {
		return err
	}

	emit(shimEvent{T: "ready", Addr: in.Address()})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for st := range states {
			_ = reg.update(st)
		}
	}()
	select {
	case <-done:
	case <-sig:
	}
	return nil
}

// configDirsEnv tells a shim which config directories to register in, as a JSON
// list. Unset means the one ccsock.ConfigDir names.
const configDirsEnv = "CCSOCK_SHIM_CONFIG_DIRS"

// registryDirs returns the sessions directories to register in, creating them
// when missing. Of several accounts, those that are gone are left out: making
// the directory would bring a removed account back.
func registryDirs() ([]string, error) {
	list := os.Getenv(configDirsEnv)
	if list == "" {
		dir, err := ccsock.SessionsDir()
		if err != nil {
			return nil, err
		}
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, err
		}
		return []string{resolved(dir)}, nil
	}
	var configDirs []string
	if err := json.Unmarshal([]byte(list), &configDirs); err != nil {
		return nil, fmt.Errorf("shim: reading %s: %w", configDirsEnv, err)
	}
	out, err := sessionsDirs(configDirs)
	if len(out) == 0 {
		return nil, fmt.Errorf("shim: no account to register in: %w", err)
	}
	return out, nil
}

// sessionsDirs returns the sessions directories of those config directories
// that are there, and what was wrong with the others.
func sessionsDirs(configDirs []string) ([]string, error) {
	var out []string
	var errs []error
	for _, c := range configDirs {
		dir := ccsock.Account{ConfigDir: c}.SessionsDir()
		if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
			errs = append(errs, err)
			continue
		}
		out = append(out, resolved(dir))
	}
	return out, errors.Join(errs...)
}

// resolved is dir without links, so that the shim removes its entry where it
// wrote it, also when ~/.claude has been switched to another account since.
func resolved(dir string) string {
	if real, err := filepath.EvalSymlinks(dir); err == nil {
		return real
	}
	return dir
}

// registry is the shim's entry in Claude Code's session registry, one copy in
// each account it is shown to.
type registry struct {
	paths  []string
	mu     sync.Mutex
	rec    map[string]any
	dirty  bool // the last write failed
	closed bool // removed; never written again
}

func newRegistry(name, cwd, sockPath string) (*registry, error) {
	dirs, err := registryDirs()
	if err != nil {
		return nil, err
	}
	pid := os.Getpid()
	tok, err := ccsock.ProcessStartToken(pid)
	if err != nil {
		return nil, fmt.Errorf("shim: reading own start token: %w", err)
	}
	now := time.Now().UnixMilli()
	rec := map[string]any{
		"pid":                 pid,
		"sessionId":           uuid(),
		"cwd":                 cwd,
		"startedAt":           now,
		"procStart":           tok,
		"peerProtocol":        1,
		"kind":                "interactive",
		"entrypoint":          "ccsock-shim",
		"messagingSocketPath": sockPath,
		"name":                name,
		"nameSource":          "user",
		"nameSince":           now,
		"status":              "idle",
		"updatedAt":           now,
		"statusUpdatedAt":     now,
		Marker:                true,
	}
	if d := pidDomain(); d != "" {
		rec["pidDomain"] = d
	}
	return &registry{rec: rec, paths: entryPaths(dirs, pid)}, nil
}

// entryPaths are the paths of the entry of the shim with this PID in the given
// sessions directories.
func entryPaths(dirs []string, pid int) []string {
	var out []string
	for _, dir := range dirs {
		out = append(out, filepath.Join(dir, fmt.Sprintf("%d.json", pid)))
	}
	return out
}

// move registers in these config directories instead, and reports whether that
// changed anything. The entry is taken out of the others here, and written to
// the new ones with the next write. Call with r.mu held, or before the entry is
// shared.
func (r *registry) move(configDirs []string) bool {
	dirs, _ := sessionsDirs(configDirs)
	paths := entryPaths(dirs, os.Getpid())
	if slices.Equal(paths, r.paths) {
		return false
	}
	for _, path := range r.paths {
		if !slices.Contains(paths, path) {
			removeEntry(path)
		}
	}
	r.paths = paths
	return true
}

func removeEntry(path string) {
	os.Remove(path + ".tmp")
	os.Remove(path)
}

// update applies a state line and rewrites the entry if anything changed, if the
// last write failed, or if a copy is gone.
func (r *registry) update(st stateLine) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	gone := func(path string) bool { _, err := os.Lstat(path); return errors.Is(err, os.ErrNotExist) }
	if !r.apply(st) && !r.dirty && !slices.ContainsFunc(r.paths, gone) {
		return nil
	}
	return r.writeLocked()
}

// remove deletes the entry for good: a state line arriving after it cannot
// write it back.
func (r *registry) remove() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = true
	for _, path := range r.paths {
		removeEntry(path)
	}
}

// apply copies a state line into the entry and reports whether anything
// changed. Call with r.mu held, or before the entry is shared.
func (r *registry) apply(st stateLine) bool {
	now := time.Now().UnixMilli()
	changed := len(st.Dirs) > 0 && !r.closed && r.move(st.Dirs)
	if s := shownStatus(st.Status); r.rec["status"] != s {
		r.rec["status"], r.rec["statusUpdatedAt"] = s, now
		changed = true
	}
	if st.Started > 0 && st.Started <= now && r.rec["startedAt"] != st.Started {
		r.rec["startedAt"] = st.Started
		changed = true
	}
	bridge := st.Bridge
	if !ValidBridge(bridge) {
		bridge = ""
	}
	if old, _ := r.rec["bridgeSessionId"].(string); old != bridge {
		if bridge == "" {
			delete(r.rec, "bridgeSessionId")
		} else {
			r.rec["bridgeSessionId"] = bridge
		}
		changed = true
	}
	if changed {
		r.rec["updatedAt"] = now
	}
	return changed
}

func (r *registry) write() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.writeLocked()
}

// writeLocked replaces each copy of the entry atomically, so ListAgents never
// reads half of one. It fails only when no copy could be written; a copy that
// could not is tried again at the next update.
func (r *registry) writeLocked() error {
	if r.closed {
		return nil
	}
	data, err := json.Marshal(r.rec)
	if err != nil {
		return err
	}
	var errs []error
	for _, path := range r.paths {
		tmp := path + ".tmp"
		err := os.WriteFile(tmp, data, 0o600)
		if err == nil {
			err = os.Rename(tmp, path)
		}
		if err != nil {
			errs = append(errs, err)
		}
	}
	r.dirty = len(errs) > 0
	if len(errs) < len(r.paths) {
		return nil
	}
	return errors.Join(errs...)
}

// Sweep removes registry entries left by shims that are no longer running
// (an owner that was killed hard). Claude Code also drops entries for dead
// processes, but only when it lists sessions. Call it before starting a Pool.
//
// It leaves alone entries written in another PID namespace, such as by a
// container that shares this config directory: their PIDs mean nothing here,
// so a shim that is running there would look dead from here.
func Sweep() {
	all, _ := ccsock.ListSessions()
	sweep(all)
}

// SweepIn is Sweep over the given accounts. Call it with the Accounts the Pool
// is given; nil is the one directory ccsock.ConfigDir names, as it is there.
func SweepIn(accounts []ccsock.Account) {
	all, _ := ccsock.ListSessionsIn(accounts)
	sweep(all)
}

func sweep(all []ccsock.Session) {
	ours := pidDomain()
	for _, s := range all {
		if !IsShim(s) || s.File == "" {
			continue
		}
		if d, _ := s.Raw["pidDomain"].(string); d != ours {
			continue
		}
		if !live(s) {
			_ = os.Remove(s.File)
		}
	}
}

// Marker is the registry field every shim writes, so a shim is never
// mistaken for a real Claude Code session.
const Marker = "ccsockShim"

// IsShim reports whether a registry entry is a shim's rather than a real
// Claude Code session's.
func IsShim(s ccsock.Session) bool {
	return s.Raw[Marker] == true
}

// live is true when the registry entry's process is running and is the one
// that wrote it, not an unrelated process on a recycled PID.
func live(s ccsock.Session) bool {
	if !s.Running() {
		return false
	}
	if s.ProcStart == "" {
		return true
	}
	tok, err := ccsock.ProcessStartToken(s.PID)
	return err != nil || tok == s.ProcStart
}

// pidDomain mirrors what Claude Code writes: the machine id plus the PID
// namespace, so a session in another container is not mistaken for ours.
func pidDomain() string {
	if runtime.GOOS != "linux" {
		return ""
	}
	mid, err := os.ReadFile("/etc/machine-id")
	if err != nil {
		return ""
	}
	ns, err := os.Readlink("/proc/self/ns/pid")
	if err != nil {
		return ""
	}
	return "linux:" + strings.TrimSpace(string(mid)) + ":" + ns
}

func uuid() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}
