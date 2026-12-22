// Command cc-send exercises the ccsock library from the shell: list the Claude
// Code sessions registered on this machine, and send one of them a message.
//
//	cc-send list
//	cc-send send --session <uuid> "the migration finished"
//	cc-send send --pid 1234 --name-as deploy-bot "build is green"
//	cc-send send --to uds:/run/user/1000/cc-socks/1234.sock "hello" --wait-receipt
package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	ccsock "github.com/PeterSR/claude-code-socket-transport"
)

// exitError marks a run error with the process exit code it should produce,
// so a script driving cc-send can tell a denied or expired receipt apart from
// a plain send failure, and a receipt timeout apart from both.
type exitError struct {
	code int
	err  error
}

func (e *exitError) Error() string { return e.err.Error() }
func (e *exitError) Unwrap() error { return e.err }

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "cc-send:", err)
		code := 1
		var ee *exitError
		if errors.As(err, &ee) {
			code = ee.code
		}
		os.Exit(code)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		usage()
		return errors.New("no command given")
	}
	switch args[0] {
	case "list":
		return listCmd(args[1:])
	case "send":
		return sendCmd(args[1:])
	case "rename":
		return renameCmd(args[1:])
	case "self":
		return selfCmd()
	case "-h", "--help", "help":
		usage()
		return nil
	default:
		usage()
		return fmt.Errorf("unknown command %q", args[0])
	}
}

func usage() {
	fmt.Fprint(os.Stderr, `usage:
  cc-send list [--json] [--all]
  cc-send send (--session <uuid> | --pid <n> | --name <name> | --to <addr>) [flags] <text>
  cc-send rename (--pid <n> | --to <addr>) <new-name>
  cc-send self

list, send and rename take --account to look beyond the current config
directory: --account all, or names such as --account work,personal

send flags:
  --priority now|next|later   queue placement (default next)
  --name-as <name>            attribute the message to this sender name
  --from <uds-addr>           reply address to put on the message; a bare
                              socket path is accepted too
  --wait-receipt <duration>   bind a temporary inbox, set --from to it, and
                              report delivery receipts for this long
  --no-auth                   send without an auth frame
  --timeout <duration>        send timeout (default 5s)

flags must come before the message text. Use -- to end flag parsing so a
message that starts with a dash is not read as one:
  cc-send send --pid 1234 -- "-starts-with-a-dash"

send exit codes:
  0   sent, and, with --wait-receipt, delivered or acknowledged
  1   usage error or send failure
  2   the receiving session denied the message, or a held message expired
  3   --wait-receipt elapsed with no terminal receipt
`)
}

// accountFlag adds --account to fs. The returned function gives the accounts
// it names, nil for the current config directory alone.
func accountFlag(fs *flag.FlagSet) func() ([]ccsock.Account, error) {
	v := fs.String("account", "", "all, or a comma separated list of account names")
	return func() ([]ccsock.Account, error) {
		switch *v {
		case "":
			return nil, nil
		case "all":
			found, err := ccsock.Accounts()
			if len(found) > 0 && err != nil {
				fmt.Fprintln(os.Stderr, "cc-send:", err)
				err = nil
			}
			return found, err
		}
		return ccsock.Accounts(strings.Split(*v, ",")...)
	}
}

func listCmd(args []string) error {
	fs := flag.NewFlagSet("list", flag.ContinueOnError)
	asJSON := fs.Bool("json", false, "emit JSON")
	all := fs.Bool("all", false, "include sessions whose socket does not answer")
	account := accountFlag(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}

	accounts, err := account()
	if err != nil {
		return err
	}
	sessions, err := ccsock.ListSessionsIn(accounts)
	sessions = ccsock.OnePerProcess(sessions)
	if err != nil {
		if len(sessions) == 0 {
			return err
		}
		fmt.Fprintln(os.Stderr, "cc-send:", err)
	}

	// Probe every session's socket in parallel: run serially, twenty stale
	// entries at 300ms each cost six seconds. Each goroutine owns a distinct
	// slice index, so no shared-slice append or lock is needed.
	live := make([]bool, len(sessions))
	var wg sync.WaitGroup
	for i, s := range sessions {
		wg.Add(1)
		go func(i int, s ccsock.Session) {
			defer wg.Done()
			live[i] = s.Reachable(300 * time.Millisecond)
		}(i, s)
	}
	wg.Wait()

	type row struct {
		PID       int    `json:"pid"`
		SessionID string `json:"sessionId"`
		Name      string `json:"name"`
		Kind      string `json:"kind"`
		Status    string `json:"status"`
		CWD       string `json:"cwd"`
		Socket    string `json:"socket"`
		Address   string `json:"address"`
		Account   string `json:"account,omitempty"`
		Live      bool   `json:"live"`
		configDir string
	}
	rows := make([]row, 0, len(sessions))
	for i, s := range sessions {
		if !live[i] && !*all {
			continue
		}
		rows = append(rows, row{
			PID: s.PID, SessionID: s.SessionID, Name: s.Name, Kind: s.Kind,
			Status: s.Status, CWD: s.CWD, Socket: s.SocketPath,
			Address: s.Address(), Account: s.Account.Name, Live: live[i],
			configDir: s.Account.ConfigDir,
		})
	}

	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(rows)
	}

	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	if accounts != nil {
		fmt.Fprint(w, "ACCOUNT\t")
	}
	fmt.Fprintln(w, "PID\tLIVE\tNAME\tKIND\tSTATUS\tSESSION ID\tCWD")
	for _, r := range rows {
		if accounts != nil {
			fmt.Fprintf(w, "%s\t", cmp.Or(r.Account, r.configDir))
		}
		fmt.Fprintf(w, "%d\t%s\t%s\t%s\t%s\t%s\t%s\n",
			r.PID, yesNo(r.Live), dash(r.Name), dash(r.Kind), dash(r.Status), dash(r.SessionID), dash(r.CWD))
	}
	return w.Flush()
}

func yesNo(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func sendCmd(args []string) error {
	fs := flag.NewFlagSet("send", flag.ContinueOnError)
	sessionID := fs.String("session", "", "target session UUID")
	pid := fs.Int("pid", 0, "target PID")
	name := fs.String("name", "", "target session name")
	to := fs.String("to", "", "target uds: address or socket path")
	priority := fs.String("priority", "next", "now, next, or later")
	nameAs := fs.String("name-as", "", "sender name to attribute the message to")
	from := fs.String("from", "", "reply address to put on the message")
	waitReceipt := fs.Duration("wait-receipt", 0, "bind a temporary inbox and report receipts for this long")
	noAuth := fs.Bool("no-auth", false, "send without an auth frame")
	timeout := fs.Duration("timeout", 5*time.Second, "send timeout")
	account := accountFlag(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}

	text := strings.TrimSpace(strings.Join(fs.Args(), " "))
	if text == "" {
		return errors.New("no message text given")
	}

	accounts, err := account()
	if err != nil {
		return err
	}
	client := &ccsock.Client{Timeout: *timeout, NoAuth: *noAuth, Accounts: accounts}
	msg := ccsock.Message{
		Text:     text,
		Priority: ccsock.Priority(*priority),
		FromName: *nameAs,
	}
	if *from != "" {
		// Message.From must be a well-formed uds: address now, but the CLI
		// stays lenient: ParseAddress accepts a bare socket path too, and
		// Address re-renders whichever form the user gave us.
		p, err := ccsock.ParseAddress(*from)
		if err != nil {
			return fmt.Errorf("--from: %w", err)
		}
		msg.From = ccsock.Address(p)
	}

	var inbox *ccsock.Inbox
	// Buffered and drained with a non-blocking send below: OnReceipt runs on
	// the inbox's connection goroutine, so a full channel must never block it.
	receipts := make(chan ccsock.Receipt, 16)
	if *waitReceipt > 0 {
		var err error
		inbox, err = ccsock.Listen(ccsock.InboxConfig{
			OnReceipt: func(r ccsock.Receipt) {
				select {
				case receipts <- r:
				default:
					fmt.Fprintln(os.Stderr, "receipt dropped: receiver is behind")
				}
			},
		})
		if err != nil {
			return err
		}
		defer inbox.Close()
		msg.From = inbox.Address()
		fmt.Fprintf(os.Stderr, "listening for receipts on %s\n", inbox.Address())
	}
	if msg.From == "" {
		msg.From = ccsock.SelfAddress()
	}

	ctx := context.Background()
	var msgID string
	switch {
	case *sessionID != "":
		msgID, err = client.SendToSessionID(ctx, *sessionID, msg)
	case *pid != 0:
		msgID, err = client.SendToPID(ctx, *pid, msg)
	case *name != "":
		msgID, err = client.SendToName(ctx, *name, msg)
	case *to != "":
		msgID, err = client.SendToAddress(ctx, *to, msg)
	default:
		return errors.New("pick a target with --session, --pid, --name, or --to")
	}
	if err != nil {
		return err
	}
	fmt.Println(msgID)

	if *waitReceipt > 0 {
		deadline := time.After(*waitReceipt)
		for {
			select {
			case r := <-receipts:
				fmt.Fprintf(os.Stderr, "receipt: %s (msg %s) %s\n", r.Status, r.OrigMsgID, r.Reason)
				switch r.Status {
				case ccsock.StatusHeld:
					continue
				case ccsock.StatusDenied, ccsock.StatusExpired:
					return &exitError{code: 2, err: fmt.Errorf("message was %s", r.Status)}
				default:
					return nil
				}
			case <-deadline:
				return &exitError{code: 3, err: errors.New("timed out waiting for a receipt")}
			}
		}
	}
	return nil
}

func renameCmd(args []string) error {
	fs := flag.NewFlagSet("rename", flag.ContinueOnError)
	pid := fs.Int("pid", 0, "target PID")
	to := fs.String("to", "", "target uds: address or socket path")
	account := accountFlag(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	newName := strings.TrimSpace(strings.Join(fs.Args(), " "))
	if newName == "" {
		return errors.New("no new name given")
	}

	accounts, err := account()
	if err != nil {
		return err
	}
	client := &ccsock.Client{Accounts: accounts}
	switch {
	case *pid != 0:
		s, err := client.FindByPID(*pid)
		if err != nil {
			return err
		}
		// RenameSession stamps the session ID, so a stale registry entry
		// cannot rename whatever now listens on that path.
		return client.RenameSession(context.Background(), s, newName)
	case *to != "":
		p, err := ccsock.ParseAddress(*to)
		if err != nil {
			return err
		}
		return client.Rename(context.Background(), p, newName)
	default:
		return errors.New("pick a target with --pid or --to")
	}
}

func selfCmd() error {
	sock := ccsock.SelfSocketPath()
	if sock == "" {
		fmt.Println("not running inside a Claude Code session with messaging")
		return nil
	}
	fmt.Println("socket: ", sock)
	fmt.Println("address:", ccsock.SelfAddress())
	fmt.Println("token:  ", tokenState())
	return nil
}

func tokenState() string {
	if ccsock.SelfToken() == "" {
		return "unset"
	}
	return "set"
}
