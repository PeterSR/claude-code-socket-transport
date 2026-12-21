package ccsock

import (
	"context"
	"errors"
	"os"
	"path/filepath"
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
	}
	return home, sessions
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
	if got, err := ListSessionsIn(nil); err != nil || len(got) != 0 {
		t.Errorf("no accounts: %v %+v", err, got)
	}
	// unchanged for a caller that names none: only ~/.claude
	if got, err := ListSessions(); err != nil || len(got) != 0 {
		t.Errorf("ListSessions: %v %+v", err, got)
	}
	// a sessions directory shared through a link is read once
	if err := os.Symlink(filepath.Join(home, ".claude-work", "sessions"), filepath.Join(home, "linked")); err == nil {
		must(t, os.MkdirAll(filepath.Join(home, ".claude-zed"), 0o700))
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
