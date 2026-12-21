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
	// ConfigDir is the account's config directory.
	ConfigDir string
}

// Accounts returns the accounts to look for sessions in, for ListSessionsIn,
// Client.Accounts and the shim package.
//
// Without names it returns every account that can be read, each login once,
// and $CLAUDE_CONFIG_DIR as well when that is a directory of its own. With
// names it returns those, in that order; a name that does not exist is an
// error, so a typo does not look like an account with no sessions.
//
// Accounts are found as the claude-code-multi-account spec describes:
// ~/.claude is "default" and ~/.claude-<name> is "<name>". Call it again to
// notice an account that was added later.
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
		out = append(out, Account{Name: a.Name, ConfigDir: a.ConfigDir})
	}
	if d := os.Getenv("CLAUDE_CONFIG_DIR"); d != "" && len(names) == 0 && !holdsDir(out, d) {
		out = append(out, Account{ConfigDir: d})
	}
	return out, nil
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
