package ccsock

import (
	"errors"
	"fmt"
	"path/filepath"

	multiaccount "github.com/PeterSR/claude-code-multi-account-spec/go"
)

// Account is one Claude Code account on this machine: a config directory with
// a login, a session registry and inbox keys of its own.
type Account struct {
	// Name is the account's name, "default" for ~/.claude. It is empty for a
	// directory without one, such as a $CLAUDE_CONFIG_DIR somewhere else. Show
	// ConfigDir then.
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
	Login Login
}

// Login says who is signed in to an account, by Claude Code's own ids. One
// person's account can belong to several organizations, each with limits of its
// own, so both are needed. Two logins are the same when they are ==.
type Login struct {
	AccountUUID      string
	OrganizationUUID string
}

// Accounts returns the accounts to look for sessions in, for ListSessionsIn,
// Client.Accounts and the shim package.
//
// Without names, also when the list is empty, it returns every account that can
// be read, each directory once, and the one of $CLAUDE_CONFIG_DIR as well. That
// is an empty list when Claude Code has not been used on this machine, and
// "default" need not be in it. A link that leads nowhere is left out. When an
// account cannot be read, or a directory that has to be listed cannot be, the
// accounts that were found are returned together with an error that names what
// is missing. A caller that can do with those goes on with the list.
//
// With names it returns those, in that order; a name that does not exist is an
// error, so a typo does not look like an account with no sessions. Besides a
// name it takes the id of a managed home, or a login as
// <accountUuid>.<organizationUuid>.
//
// Accounts are found as the claude-code-multi-account spec describes:
// ~/.claude is "default", and ~/.claude-<name> is "<name>" once Claude Code has
// run on it. When ~/.claude is a link to one of the others, that account is
// listed once, under its own name. Call it again to notice an account that was
// added, renamed or switched later.
func Accounts(names ...string) ([]Account, error) {
	in, err := multiaccount.FromProcess()
	if err != nil {
		return nil, fmt.Errorf("ccsock: finding accounts: %w", err)
	}
	var found []multiaccount.DetectedAccount
	if len(names) > 0 {
		found, err = multiaccount.SelectAccounts(in, names, multiaccount.DetectOptions{})
	} else {
		found, err = allAccounts(in)
	}
	if err != nil {
		err = fmt.Errorf("ccsock: finding accounts: %w", err)
		if found == nil {
			return nil, err
		}
	}
	out := make([]Account, 0, len(found))
	for _, a := range found {
		acc := Account{Name: a.Name, Home: a.Home, ConfigDir: a.ConfigDir}
		if a.Login != nil {
			acc.Login = Login{AccountUUID: a.Login.AccountUUID, OrganizationUUID: a.Login.OrganizationUUID}
		}
		out = append(out, acc)
	}
	return out, err
}

func allAccounts(in multiaccount.Inputs) ([]multiaccount.DetectedAccount, error) {
	d, err := multiaccount.Detect(in, multiaccount.DetectOptions{})
	var known *multiaccount.Error
	if errors.As(err, &known) && known.Code == multiaccount.CodeClaudeNotFound {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	for _, w := range d.Warnings {
		if w.Code == multiaccount.WarnListingFailed {
			err = errors.Join(err, fmt.Errorf("%s cannot be listed", w.Path))
		}
	}
	named := map[string]bool{}
	for _, a := range d.Unavailable {
		if a.State == multiaccount.StateDangling || named[a.Key] {
			continue
		}
		named[a.Key] = true
		if a.Label == a.ConfigDir {
			err = errors.Join(err, fmt.Errorf("%s cannot be read", a.ConfigDir))
		} else {
			err = errors.Join(err, fmt.Errorf("account %q (%s) cannot be read", a.Label, a.ConfigDir))
		}
	}
	return d.Accounts, err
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
