package ccsock

import (
	"fmt"
	"os"
	"path/filepath"

	multiaccount "github.com/PeterSR/claude-code-multi-account-spec/go"
)

// Account is one Claude Code account on this machine: a config directory with
// a login, a session registry and inbox keys of its own.
type Account struct {
	// Name is the account's name, "default" for ~/.claude. It is empty for a
	// $CLAUDE_CONFIG_DIR that is not a named account.
	Name string
	// Home is the id of the account's managed home, such as h.0123456789ab, and
	// empty when the account is an ordinary ~/.claude-<name> directory. Names
	// can be changed and this cannot, so store Home, when there is one, to find
	// the account again. Accounts accepts it.
	Home string
	// ConfigDir is the account's config directory.
	ConfigDir string
	// Login is who was signed in there when Accounts read it, by Claude Code's
	// own ids. It is the zero Login when nobody was, or when that is not known.
	// Name is only a local alias, so compare logins to tell whether accounts on
	// two machines, or two directories here, are the same one.
	Login multiaccount.Login
}

// Accounts returns the accounts to look for sessions in, for ListSessionsIn,
// Client.Accounts and the shim package.
//
// Without names it returns every account that can be read, each directory
// once, and $CLAUDE_CONFIG_DIR as well when that is a directory of its own. With
// names it returns those, in that order; a name that does not exist is an
// error, so a typo does not look like an account with no sessions. Besides a
// name it takes the id of a managed home, or a login as
// <accountUuid>.<organizationUuid>.
//
// Accounts are found as the claude-code-multi-account spec describes:
// ~/.claude is "default" and ~/.claude-<name> is "<name>". When ~/.claude is a
// link to one of the others, that account is listed once, under its own name.
// Call it again to notice an account that was added, renamed or switched later.
func Accounts(names ...string) ([]Account, error) {
	in, err := multiaccount.FromProcess()
	if err != nil {
		return nil, fmt.Errorf("ccsock: finding accounts: %w", err)
	}
	found, err := multiaccount.SelectAccounts(in, names)
	if err != nil {
		return nil, fmt.Errorf("ccsock: finding accounts: %w", err)
	}
	out := make([]Account, 0, len(found)+1)
	for _, a := range found {
		acc := Account{Name: a.Name, ConfigDir: a.ConfigDir, Login: loginOrZero(a.Login)}
		if a.Home != nil {
			acc.Home = *a.Home
		}
		out = append(out, acc)
	}
	if d := os.Getenv("CLAUDE_CONFIG_DIR"); d != "" && len(names) == 0 && !holdsDir(out, d) {
		out = append(out, Account{ConfigDir: d, Login: loginInDir(in, d)})
	}
	return out, nil
}

func loginOrZero(l *multiaccount.Login) multiaccount.Login {
	if l == nil {
		return multiaccount.Login{}
	}
	return *l
}

// loginInDir is the login of a config directory that is not a named account.
// Only the directory is asked about, so nothing else in the environment may
// choose an account.
func loginInDir(in multiaccount.Inputs, dir string) multiaccount.Login {
	in.Env = map[string]string{multiaccount.EnvConfigDir: dir}
	res, err := multiaccount.Resolve(in, multiaccount.ResolveOptions{})
	if err != nil {
		return multiaccount.Login{}
	}
	l, err := multiaccount.LoginFor(in, res)
	if err != nil {
		return multiaccount.Login{}
	}
	return loginOrZero(l)
}

func holdsDir(accounts []Account, dir string) bool {
	want, err := os.Stat(dir)
	for _, a := range accounts {
		if filepath.Clean(a.ConfigDir) == filepath.Clean(dir) {
			return true
		}
		if got, gerr := os.Stat(a.ConfigDir); err == nil && gerr == nil && os.SameFile(got, want) {
			return true
		}
	}
	return false
}

// SessionsDir returns the account's directory of session registry files and
// inbox keys.
func (a Account) SessionsDir() string { return filepath.Join(a.ConfigDir, "sessions") }

// accountsOr returns accounts, or the one directory ConfigDir names when
// accounts is nil.
func accountsOr(accounts []Account) ([]Account, error) {
	if accounts != nil {
		return accounts, nil
	}
	dir, err := ConfigDir()
	if err != nil {
		return nil, err
	}
	return []Account{{ConfigDir: dir}}, nil
}
