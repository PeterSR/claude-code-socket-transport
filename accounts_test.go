package ccsock

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// accountHome makes a home with the given accounts and returns the sessions
// directory of each. "default" is ~/.claude.
func accountHome(t *testing.T, names ...string) (home string, sessions map[string]string) {
	t.Helper()
	home = t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	os.Unsetenv("CLAUDE_CONFIG_DIR")
	t.Setenv("CLAUDE_CODE_MESSAGING_SOCKET", "")
	t.Setenv("CLAUDE_CODE_MULTI_ACCOUNT", "")
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("LOCALAPPDATA", "")
	sessions = map[string]string{}
	for _, n := range names {
		dir := ".claude-" + n
		if n == "default" {
			dir = ".claude"
		}
		sessions[n] = filepath.Join(home, dir, "sessions")
		if err := os.MkdirAll(sessions[n], 0o700); err != nil {
			t.Fatal(err)
		}
		if n != "default" {
			used(t, filepath.Join(home, dir))
		}
	}
	return home, sessions
}

// used makes a directory an account, as a first start of Claude Code does.
func used(t *testing.T, configDir string) {
	t.Helper()
	must(t, os.WriteFile(filepath.Join(configDir, ".claude.json"), []byte("{}"), 0o600))
}

func accountNames(as []Account) string {
	var out []string
	for _, a := range as {
		out = append(out, a.Name)
	}
	return strings.Join(out, ",")
}

func mustAccounts(t *testing.T, names ...string) []Account {
	t.Helper()
	as, err := Accounts(names...)
	if err != nil {
		t.Fatal(err)
	}
	return as
}

func TestAccounts(t *testing.T) {
	home, _ := accountHome(t, "default", "work", "personal")
	if got := accountNames(mustAccounts(t)); got != "default,personal,work" {
		t.Errorf("all: %s", got)
	}
	if got := accountNames(mustAccounts(t, "work", "default")); got != "work,default" {
		t.Errorf("named: %s", got)
	}
	if got := accountNames(mustAccounts(t, []string{}...)); got != "default,personal,work" {
		t.Errorf("an empty list is every account: %s", got)
	}
	if _, err := Accounts("wrok"); err == nil {
		t.Error("a name that does not exist must be an error")
	}

	// the current directory counts once when it is an account
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(home, ".claude-work")+"/")
	if got := accountNames(mustAccounts(t)); got != "default,personal,work" {
		t.Errorf("current is an account: %s", got)
	}
	// and is added, without a name, when it is not
	other := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", other)
	all := mustAccounts(t)
	if last := all[len(all)-1]; len(all) != 4 || last != (Account{ConfigDir: other}) {
		t.Errorf("current is not an account: %+v", all)
	}
	if got := accountNames(mustAccounts(t, "work")); got != "work" {
		t.Errorf("named accounts only: %s", got)
	}
}

func TestListSessionsIn(t *testing.T) {
	home, dirs := accountHome(t, "default", "work", "personal")
	writeSession(t, dirs["work"], 301, "s301", "w", "/x/1.sock", 2000)
	writeSession(t, dirs["personal"], 302, "s302", "p", "/x/2.sock", 1000)

	got, err := ListSessionsIn(mustAccounts(t))
	if err != nil || len(got) != 2 || got[0].Account.Name != "personal" || got[1].Account.Name != "work" {
		t.Fatalf("%v %+v", err, got)
	}
	if got[1].Account.ConfigDir != filepath.Join(home, ".claude-work") {
		t.Errorf("config dir %s", got[1].Account.ConfigDir)
	}
	if got, _ := ListSessionsIn(mustAccounts(t, "work")); len(got) != 1 || got[0].PID != 301 {
		t.Errorf("one account: %+v", got)
	}
	if got, err := ListSessionsIn([]Account{}); err != nil || len(got) != 0 {
		t.Errorf("no accounts: %v %+v", err, got)
	}
	// unchanged for a caller that names none: only ~/.claude
	if got, err := ListSessions(); err != nil || len(got) != 0 {
		t.Errorf("ListSessions: %v %+v", err, got)
	}
	// a sessions directory shared through a link is read once
	if err := os.Symlink(filepath.Join(home, ".claude-work", "sessions"), filepath.Join(home, "linked")); err == nil {
		must(t, os.MkdirAll(filepath.Join(home, ".claude-zed"), 0o700))
		used(t, filepath.Join(home, ".claude-zed"))
		must(t, os.Rename(filepath.Join(home, "linked"), filepath.Join(home, ".claude-zed", "sessions")))
		if got, _ := ListSessionsIn(mustAccounts(t)); len(got) != 2 {
			t.Errorf("shared directory: %+v", got)
		}
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestListSessionsInKeepsWhatItCouldRead(t *testing.T) {
	home, dirs := accountHome(t, "work", "broken")
	writeSession(t, dirs["work"], 301, "s301", "w", "/x/1.sock", 1)
	must(t, os.Remove(dirs["broken"]))
	must(t, os.WriteFile(filepath.Join(home, ".claude-broken", "sessions"), nil, 0o600))
	accounts := mustAccounts(t)
	got, err := ListSessionsIn(accounts)
	if err == nil || len(got) != 1 {
		t.Fatalf("%v %+v", err, got)
	}
	c := &Client{Accounts: accounts}
	if s, err := c.FindByName("w"); err != nil || s.PID != 301 {
		t.Errorf("found in a readable account: %v %+v", err, s)
	}
	if _, err := c.FindByName("nobody"); err == nil || errors.Is(err, ErrNotFound) {
		t.Errorf("the unreadable account may hold it: %v", err)
	}
}

func TestFindByPIDPassesOverAnOldEntry(t *testing.T) {
	_, dirs := accountHome(t, "work", "personal")
	pid := os.Getpid()
	token, err := ProcessStartToken(pid)
	if err != nil {
		t.Skip("no process start tokens on this platform:", err)
	}
	writeSessionWithProcStart(t, dirs["personal"], pid, "old", "not this process")
	writeSessionWithProcStart(t, dirs["work"], pid, "current", token)
	c := &Client{Accounts: mustAccounts(t)}
	if s, err := c.FindByPID(pid); err != nil || s.SessionID != "current" || s.Account.Name != "work" {
		t.Fatalf("%v %+v", err, s)
	}
	writeSessionWithProcStart(t, dirs["work"], pid, "current", "nor this")
	if _, err := c.FindByPID(pid); !errors.Is(err, ErrAmbiguous) {
		t.Errorf("got %v, want ErrAmbiguous", err)
	}
}

// TestSendUsesTheSessionsOwnToken covers the reason a Session remembers its
// account: the token is only there.
func TestSendUsesTheSessionsOwnToken(t *testing.T) {
	const token = "0123456789abcdef0123456789abcdef"
	_, dirs := accountHome(t, "default", "work")
	inbox := newFakeInbox(t)
	writeSession(t, dirs["work"], os.Getpid(), "s1", "w", inbox.path, 1)
	writeKeyFile(t, dirs["work"], os.Getpid(), inbox.path, token, "")
	accounts := mustAccounts(t)
	sessions, err := ListSessionsIn(accounts)
	if err != nil || len(sessions) != 1 {
		t.Fatalf("%v %+v", err, sessions)
	}
	ctx, msg := context.Background(), Message{Text: "hi"}
	sends := map[string]struct {
		send func() (string, error)
		auth bool
	}{
		"a session, no accounts": {func() (string, error) { return New().Send(ctx, sessions[0], msg) }, true},
		"by name, accounts":      {func() (string, error) { return (&Client{Accounts: accounts}).SendToName(ctx, "w", msg) }, true},
		"by address, accounts": {func() (string, error) {
			return (&Client{Accounts: accounts}).SendToAddress(ctx, Address(inbox.path), msg)
		}, true},
		"by address, one directory": {func() (string, error) { return New().SendToAddress(ctx, Address(inbox.path), msg) }, false},
	}
	for what, s := range sends {
		if _, err := s.send(); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		// the token, if any, is a line of its own before the message
		first := inbox.next(t)
		got := strings.Contains(first, token)
		if got {
			inbox.next(t)
		}
		if got != s.auth {
			t.Errorf("%s: sent the token: %v, want %v", what, got, s.auth)
		}
	}
}

// TestVerifiedLookupsCoverAccounts: a caller that remembered a process finds it
// in any account, also when another holds an old entry for the same PID.
func TestVerifiedLookupsCoverAccounts(t *testing.T) {
	_, dirs := accountHome(t, "default", "work", "personal")
	writeSessionWithProcStart(t, dirs["personal"], 4242, "old", "100")
	writeSessionWithProcStart(t, dirs["work"], 4242, "current", "200")
	c := &Client{Accounts: mustAccounts(t)}
	if s, err := c.FindByPIDForProcess(4242, "200"); err != nil || s.Account.Name != "work" {
		t.Errorf("by process: %v %+v", err, s)
	}
	if s, err := c.FindByPIDForSession(4242, "current"); err != nil || s.Account.Name != "work" {
		t.Errorf("by session: %v %+v", err, s)
	}
	for _, start := range []string{"300", ""} {
		if _, err := c.FindByPIDForProcess(4242, start); !errors.Is(err, ErrNotFound) {
			t.Errorf("start %q: got %v, want ErrNotFound", start, err)
		}
	}
	// without accounts only the current directory counts, as before
	if _, err := FindByPIDForProcess(4242, "200"); !errors.Is(err, ErrNotFound) {
		t.Errorf("package function: %v", err)
	}
}

func TestAccountsCarryTheLogin(t *testing.T) {
	home, _ := accountHome(t, "default", "work", "twin", "empty")
	write := func(path, account, org string) {
		must(t, os.WriteFile(path, []byte(`{"oauthAccount":{"accountUuid":"`+account+`","organizationUuid":"`+org+`"}}`), 0o600))
	}
	write(filepath.Join(home, ".claude.json"), "acc-1", "org-1")
	write(filepath.Join(home, ".claude-work", ".claude.json"), "acc-1", "org-2")
	write(filepath.Join(home, ".claude-twin", ".claude.json"), "acc-1", "org-2")
	other := t.TempDir()
	write(filepath.Join(other, ".claude.json"), "acc-3", "org-3")
	t.Setenv("CLAUDE_CONFIG_DIR", other)
	// a name in the environment does not decide whose directory this is
	t.Setenv("CLAUDE_CODE_MULTI_ACCOUNT", "work")

	got := map[string]string{}
	for _, a := range mustAccounts(t) {
		got[a.Name] = a.Login.AccountUUID + "/" + a.Login.OrganizationUUID
	}
	want := map[string]string{"default": "acc-1/org-1", "work": "acc-1/org-2", "twin": "acc-1/org-2", "empty": "/", "": "acc-3/org-3"}
	for name, login := range want {
		if got[name] != login {
			t.Errorf("%q: got %q, want %q", name, got[name], login)
		}
	}
	if len(got) != len(want) {
		t.Errorf("each directory once, also with the same login: %v", got)
	}
}

// TestAccountsWithManagedHomes covers a machine where the accounts have fixed
// homes: names are links to them, and ~/.claude is a link to the active one.
func TestAccountsWithManagedHomes(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("names are links to managed homes on Linux")
	}
	home, _ := accountHome(t)
	t.Setenv("XDG_DATA_HOME", "")
	const workID, personalID = "h.0123456789ab", "h.ba9876543210"
	homes := filepath.Join(home, ".local", "share", "claude-code-multi-account", "homes")
	work, personal := filepath.Join(homes, workID), filepath.Join(homes, personalID)
	for _, d := range []string{work, personal} {
		must(t, os.MkdirAll(filepath.Join(d, "sessions"), 0o700))
	}
	link := func(target, name string) {
		t.Helper()
		_ = os.Remove(filepath.Join(home, name))
		must(t, os.Symlink(target, filepath.Join(home, name)))
	}
	link(work, ".claude-work")
	link(work, ".claude-job")
	link(personal, ".claude-personal")
	writeSession(t, filepath.Join(work, "sessions"), 301, "s301", "w", "/x/1.sock", 2000)
	writeSession(t, filepath.Join(personal, "sessions"), 302, "s302", "p", "/x/2.sock", 1000)

	for _, active := range []struct{ home, name string }{{work, "work"}, {personal, "personal"}} {
		link(active.home, ".claude")
		link(filepath.Join(active.home, ".claude.json"), ".claude.json")
		all := mustAccounts(t)
		ids := map[string]string{}
		for _, a := range all {
			ids[a.Home] = a.Name
		}
		if len(all) != 2 || ids[workID] == "" || ids[personalID] != "personal" {
			t.Fatalf("active %s: each home once: %+v", active.name, all)
		}
		if got, err := ListSessionsIn(all); err != nil || len(got) != 2 {
			t.Errorf("active %s: %v %+v", active.name, err, got)
		}
		// a name, another name for it and the id all lead to one home, whichever is active
		for _, ref := range []string{"work", "job", workID} {
			got, err := ListSessionsIn(mustAccounts(t, ref))
			if err != nil || len(got) != 1 || got[0].PID != 301 || got[0].Account.Home != workID {
				t.Errorf("active %s, %s: %v %+v", active.name, ref, err, got)
			}
		}
		// a session pinned to the home itself adds nothing
		t.Setenv("CLAUDE_CONFIG_DIR", work)
		if got := mustAccounts(t); len(got) != 2 {
			t.Errorf("active %s, pinned to a home: %+v", active.name, got)
		}
		os.Unsetenv("CLAUDE_CONFIG_DIR")
	}
}

func TestListSessionsInNilIsTheCurrentDirectory(t *testing.T) {
	home, dirs := accountHome(t, "default", "work")
	writeSession(t, dirs["work"], 301, "s301", "w", "/x/1.sock", 1)
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(home, ".claude-work"))
	if got, err := ListSessionsIn(nil); err != nil || len(got) != 1 {
		t.Errorf("%v %+v", err, got)
	}
}

// TestLookupsWithOneProcessInTwoAccounts covers a shim, which has an entry in
// every account it is shown to.
func TestLookupsWithOneProcessInTwoAccounts(t *testing.T) {
	_, dirs := accountHome(t, "work", "personal")
	inbox := newFakeInbox(t)
	for _, d := range dirs {
		writeSession(t, d, os.Getpid(), "s1", "bot", inbox.path, 1)
	}
	c := &Client{Accounts: mustAccounts(t)}
	if s, err := c.FindByName("bot"); err != nil || s.SessionID != "s1" {
		t.Errorf("by name: %v %+v", err, s)
	}
	if s, err := c.FindBySessionID("s1"); err != nil || s.Name != "bot" {
		t.Errorf("by session id: %v %+v", err, s)
	}
	if all, _ := ListSessionsIn(c.Accounts); len(all) != 2 || len(OnePerProcess(all)) != 1 {
		t.Errorf("listed: %+v", all)
	}
}

// TestLookupsPassOverAReusedPID: the socket path is made from the PID, so the
// entry an earlier process left in another account seems to be reachable.
func TestLookupsPassOverAReusedPID(t *testing.T) {
	_, dirs := accountHome(t, "work", "personal")
	token, err := ProcessStartToken(os.Getpid())
	if err != nil {
		t.Skip("no process start tokens on this platform:", err)
	}
	writeSessionWithProcStart(t, dirs["personal"], os.Getpid(), "old", "not this process")
	writeSessionWithProcStart(t, dirs["work"], os.Getpid(), "current", token)
	c := &Client{Accounts: mustAccounts(t)}
	if s, err := c.FindBySessionID("old"); !errors.Is(err, ErrNotFound) {
		t.Errorf("the earlier process: %v %+v", err, s)
	}
	if s, err := c.FindBySessionID("current"); err != nil || s.Account.Name != "work" {
		t.Errorf("the current one: %v %+v", err, s)
	}
}

func TestOnePerProcessKeepsOtherContainers(t *testing.T) {
	in := func(domain, start, id string) Session {
		return Session{PID: os.Getpid(), ProcStart: start, SessionID: id, Raw: map[string]any{"pidDomain": domain}}
	}
	token, _ := ProcessStartToken(os.Getpid())
	got := OnePerProcess([]Session{in("here", token, "a"), in("there", "7", "b"), in("there", "8", "c")})
	if len(got) != 3 {
		t.Errorf("%+v", got)
	}
}

// TestTokenOfADeadProcessInAnotherAccount: without a key of its own a session
// gets no token, rather than one that an earlier owner of the socket path left.
func TestTokenOfADeadProcessInAnotherAccount(t *testing.T) {
	_, dirs := accountHome(t, "work", "personal")
	inbox := newFakeInbox(t)
	writeSession(t, dirs["work"], os.Getpid(), "s1", "w", inbox.path, 1)
	writeKeyFile(t, dirs["personal"], os.Getpid(), inbox.path, "0123456789abcdef0123456789abcdef", "not this process")
	c := &Client{Accounts: mustAccounts(t)}
	s, err := c.FindByName("w")
	if err != nil {
		t.Fatal(err)
	}
	if tok, err := c.resolveToken(s.SocketPath, filepath.Dir(s.File)); err != nil || tok != "" {
		t.Errorf("token %q, %v", tok, err)
	}
}

// TestSessionOutlivesASwitch: a Session found through ~/.claude keeps pointing
// at the account it was found in.
func TestSessionOutlivesASwitch(t *testing.T) {
	home, dirs := accountHome(t, "work", "personal")
	def := filepath.Join(home, ".claude")
	if err := os.Symlink(filepath.Join(home, ".claude-work"), def); err != nil {
		t.Skip("no links:", err)
	}
	writeSession(t, dirs["work"], 301, "s301", "w", "/x/1.sock", 1)
	got, err := ListSessions()
	if err != nil || len(got) != 1 {
		t.Fatalf("%v %+v", err, got)
	}
	must(t, os.Remove(def))
	must(t, os.Symlink(filepath.Join(home, ".claude-personal"), def))
	if _, err := os.Stat(got[0].File); err != nil {
		t.Error(err)
	}
}

// TestSendDespiteAnUnreadableAccount: a session without a key, such as a shim,
// can be reached while another account cannot be read.
func TestSendDespiteAnUnreadableAccount(t *testing.T) {
	_, dirs := accountHome(t, "work", "personal")
	inbox := newFakeInbox(t)
	writeSession(t, dirs["work"], os.Getpid(), "s1", "w", inbox.path, 1)
	// A file where the directory should be cannot be listed, for any user.
	must(t, os.Remove(dirs["personal"]))
	must(t, os.WriteFile(dirs["personal"], nil, 0o600))
	c := &Client{Accounts: mustAccounts(t)}
	if _, err := c.SendToName(context.Background(), "w", Message{Text: "hi"}); err != nil {
		t.Error(err)
	}
}

func TestAccountsOnAnOrdinaryMachine(t *testing.T) {
	home, dirs := accountHome(t, "default")
	writeSession(t, dirs["default"], 301, "s301", "w", "/x/1.sock", 1)
	// Another tool's directory is no account.
	must(t, os.Mkdir(filepath.Join(home, ".claude-mem"), 0o700))
	all := mustAccounts(t)
	if len(all) != 1 || all[0] != (Account{Name: "default", ConfigDir: filepath.Join(home, ".claude")}) {
		t.Errorf("%+v", all)
	}
	if got, err := ListSessionsIn(all); err != nil || len(got) != 1 {
		t.Errorf("%v %+v", err, got)
	}
	// It is one that can still be named.
	if got := accountNames(mustAccounts(t, "mem")); got != "mem" {
		t.Errorf("named: %s", got)
	}
}

// Without Claude Code there are no accounts. The list is not nil, which would
// mean the one directory ConfigDir names.
func TestAccountsWithoutClaudeCode(t *testing.T) {
	accountHome(t)
	if all, err := Accounts(); err != nil || all == nil || len(all) != 0 {
		t.Errorf("%v %#v", err, all)
	}
}

func TestAccountsWithoutDefault(t *testing.T) {
	accountHome(t, "work")
	if got := accountNames(mustAccounts(t)); got != "work" {
		t.Errorf("got %s", got)
	}
}

// TestAccountsWhenHomeCannotBeListed: what was found comes with the error, since
// there may be more.
func TestAccountsWhenHomeCannotBeListed(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs a directory that cannot be listed")
	}
	home, _ := accountHome(t, "default", "work")
	must(t, os.Chmod(home, 0o100))
	t.Cleanup(func() { _ = os.Chmod(home, 0o700) })
	if all, err := Accounts(); err == nil || accountNames(all) != "default" {
		t.Errorf("%v %+v", err, all)
	}
}

// TestAccountsNamesTheUnreadable: an account that is there but cannot be read
// must not look like one that does not exist.
func TestAccountsNamesTheUnreadable(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs a directory that cannot be read")
	}
	home, dirs := accountHome(t, "default", "work")
	writeSession(t, dirs["default"], 301, "s301", "w", "/x/1.sock", 1)
	lock := func(dir string) {
		must(t, os.Chmod(dir, 0))
		t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	}
	work := filepath.Join(home, ".claude-work")
	lock(work)
	all, err := Accounts()
	if err == nil || !strings.Contains(err.Error(), `"work"`) || !strings.Contains(err.Error(), work) {
		t.Errorf("the error must name the account: %v", err)
	}
	if got, err := ListSessionsIn(all); accountNames(all) != "default" || err != nil || len(got) != 1 {
		t.Errorf("the rest: %+v %v %+v", all, err, got)
	}

	// the caller's own directory
	own := filepath.Join(t.TempDir(), "own")
	must(t, os.Mkdir(own, 0o700))
	lock(own)
	t.Setenv("CLAUDE_CONFIG_DIR", own)
	if all, err := Accounts(); err == nil || !strings.Contains(err.Error(), own) || accountNames(all) != "default" {
		t.Errorf("CLAUDE_CONFIG_DIR: %v %+v", err, all)
	}

	// nothing but accounts that cannot be read: an empty list, never nil
	must(t, os.RemoveAll(filepath.Join(home, ".claude")))
	if all, err := Accounts(); err == nil || all == nil || len(all) != 0 {
		t.Errorf("nothing readable: %v %#v", err, all)
	}
}

// TestAccountsLeavesOutALinkThatLeadsNowhere, without an error.
func TestAccountsLeavesOutALinkThatLeadsNowhere(t *testing.T) {
	home, _ := accountHome(t, "default")
	if err := os.Symlink(filepath.Join(home, "gone"), filepath.Join(home, ".claude-old")); err != nil {
		t.Skip(err)
	}
	if got := accountNames(mustAccounts(t)); got != "default" {
		t.Error(got)
	}
}

// TestAccountsWithoutAName: a home whose names are gone still has its sessions.
func TestAccountsWithoutAName(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("homes are elsewhere on Windows")
	}
	home, _ := accountHome(t, "default")
	const id = "h.0123456789ab"
	dir := filepath.Join(home, ".local", "share", "claude-code-multi-account", "homes", id)
	must(t, os.MkdirAll(filepath.Join(dir, "sessions"), 0o700))
	writeSession(t, filepath.Join(dir, "sessions"), 301, "s301", "w", "/x/1.sock", 1)
	got, err := ListSessionsIn(mustAccounts(t))
	if err != nil || len(got) != 1 || got[0].Account.Home != id {
		t.Errorf("%v %+v", err, got)
	}
}
