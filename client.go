package ccsock

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"runtime"
	"time"
)

const (
	// defaultTimeout matches the send timeout Claude Code uses.
	defaultTimeout = 5 * time.Second
	// defaultProbeTimeout matches the liveness probe Claude Code uses.
	defaultProbeTimeout = 250 * time.Millisecond
	// maxFrameBytes is the receiver's per-line limit. A longer frame makes the
	// receiver drop the connection without reading it.
	maxFrameBytes = 1 << 20
)

// Client sends frames to session inboxes. The zero value is usable; New
// returns one with the defaults spelled out.
type Client struct {
	// Timeout bounds a single send, from dial to the receiver closing the
	// connection. Zero means 5s.
	Timeout time.Duration

	// ProbeTimeout bounds a liveness probe. Zero means 250ms.
	ProbeTimeout time.Duration

	// Token overrides auth-token discovery. Leave empty to let the client find
	// the token the target published, which is what you want in almost every
	// case.
	Token string

	// NoAuth sends no auth frame even when a token is available. The receiver
	// then classes the sender as an unverified peer, which a session in
	// bypassPermissions mode holds for the user's approval.
	NoAuth bool

	// Accounts is where the client looks for sessions and for the tokens they
	// published. Nil means the one directory ConfigDir names. Set it from the
	// Accounts function to reach the sessions of every account, or some.
	Accounts []Account
}

// New returns a Client with default timeouts.
func New() *Client { return &Client{} }

var defaultClient = &Client{}

func (c *Client) timeout() time.Duration {
	if c.Timeout > 0 {
		return c.Timeout
	}
	return defaultTimeout
}

func (c *Client) probeTimeout() time.Duration {
	if c.ProbeTimeout > 0 {
		return c.ProbeTimeout
	}
	return defaultProbeTimeout
}

// Send delivers a message to a session found through the registry.
//
// When the caller left Message.SessionID empty, Send fills it from the target
// session, so a registry entry that has gone stale cannot misdeliver the
// message to whatever now listens on that path. Send returns the message ID,
// which correlates with the receipts delivered to Message.From.
func (c *Client) Send(ctx context.Context, s Session, m Message) (string, error) {
	if s.SocketPath == "" {
		return "", fmt.Errorf("ccsock: session %d has no inbox socket", s.PID)
	}
	if m.SessionID == "" {
		m.SessionID = s.SessionID
	}
	frame, err := m.frame()
	if err != nil {
		return "", err
	}
	if err := c.writeFrame(ctx, s.SocketPath, sessionDirOf(s), frame); err != nil {
		return "", err
	}
	return frame.MsgID, nil
}

// sessionDirOf is the directory a session registered itself in, which is where
// it published its token. It is empty for a Session that was not read from a
// registry.
func sessionDirOf(s Session) string {
	if s.File == "" {
		return ""
	}
	return filepath.Dir(s.File)
}

// SendToPID delivers a message to the session registered under a PID.
func (c *Client) SendToPID(ctx context.Context, pid int, m Message) (string, error) {
	s, err := findByPID(c.Accounts, pid)
	if err != nil {
		return "", err
	}
	return c.Send(ctx, s, m)
}

// SendToSessionID delivers a message to the session with the given session
// UUID. Liveness among several matching entries is resolved with c's
// ProbeTimeout, not the package default, so a slow filesystem does not get a
// live session reported stale out from under a caller who raised it.
func (c *Client) SendToSessionID(ctx context.Context, sessionID string, m Message) (string, error) {
	s, err := findBySessionID(c.Accounts, sessionID, c.probeTimeout())
	if err != nil {
		return "", err
	}
	return c.Send(ctx, s, m)
}

// SendToName delivers a message to the session answering to a name.
// Liveness among several matching entries is resolved with c's ProbeTimeout;
// see SendToSessionID.
func (c *Client) SendToName(ctx context.Context, name string, m Message) (string, error) {
	s, err := findByName(c.Accounts, name, c.probeTimeout())
	if err != nil {
		return "", err
	}
	return c.Send(ctx, s, m)
}

// SendToAddress delivers a message to a "uds:" address or an absolute socket
// path, bypassing the registry. Use it with the value from /status or from
// CLAUDE_CODE_MESSAGING_SOCKET.
func (c *Client) SendToAddress(ctx context.Context, addr string, m Message) (string, error) {
	path, err := ParseAddress(addr)
	if err != nil {
		return "", err
	}
	return c.SendToSocket(ctx, path, m)
}

// SendToSocket delivers a message to an inbox socket by path.
//
// Nothing in the protocol acknowledges delivery, so a nil error means the
// receiver accepted the connection and read the frame, not that Claude saw the
// message. The receiver still applies its own inbound controls, which can hold
// or drop it. Set Message.From and run an Inbox to learn the outcome.
func (c *Client) SendToSocket(ctx context.Context, socketPath string, m Message) (string, error) {
	frame, err := m.frame()
	if err != nil {
		return "", err
	}
	if err := c.writeFrame(ctx, socketPath, "", frame); err != nil {
		return "", err
	}
	return frame.MsgID, nil
}

// FindByPID is the package function FindByPID over c.Accounts. A session is
// registered in one account, so an entry left in another by an earlier process
// with the same PID is passed over.
func (c *Client) FindByPID(pid int) (Session, error) { return findByPID(c.Accounts, pid) }

// FindByPIDForSession is the package function FindByPIDForSession over
// c.Accounts.
func (c *Client) FindByPIDForSession(pid int, sessionID string) (Session, error) {
	return findByPIDForSession(c.Accounts, pid, sessionID)
}

// FindByPIDForProcess is the package function FindByPIDForProcess over
// c.Accounts.
func (c *Client) FindByPIDForProcess(pid int, procStart string) (Session, error) {
	return findByPIDForProcess(c.Accounts, pid, procStart)
}

// FindBySessionID is the package function FindBySessionID over c.Accounts.
func (c *Client) FindBySessionID(sessionID string) (Session, error) {
	return findBySessionID(c.Accounts, sessionID, c.probeTimeout())
}

// FindByName is the package function FindByName over c.Accounts.
func (c *Client) FindByName(name string) (Session, error) {
	return findByName(c.Accounts, name, c.probeTimeout())
}

// Rename asks a session to change the name it answers to. The session applies
// it without prompting, so use it only on sessions you own.
func (c *Client) Rename(ctx context.Context, socketPath, name string) error {
	return c.rename(ctx, socketPath, "", "", name)
}

// RenameSession is Rename addressed to a known session, stamping the
// session ID so a stale registry entry cannot rename whatever now
// listens on that path.
func (c *Client) RenameSession(ctx context.Context, s Session, name string) error {
	if s.SocketPath == "" {
		return fmt.Errorf("ccsock: session %d has no inbox socket", s.PID)
	}
	return c.rename(ctx, s.SocketPath, sessionDirOf(s), s.SessionID, name)
}

// rename builds and sends the rename control frame shared by Rename and
// RenameSession.
func (c *Client) rename(ctx context.Context, socketPath, dir, sessionID, name string) error {
	if name == "" {
		return fmt.Errorf("ccsock: rename needs a non-empty name")
	}
	msgID, err := newUUID()
	if err != nil {
		return err
	}
	return c.writeFrame(ctx, socketPath, dir, controlFrame{
		MsgV:      protocolVersion,
		MsgID:     msgID,
		Type:      "control",
		Action:    "rename",
		Name:      name,
		SessionID: sessionID,
	})
}

// writeFrame opens the socket, writes the optional auth line followed by one
// JSON line, and half-closes so the receiver sees the end of the stream. dir
// is the target's sessions directory, empty when it is not known.
func (c *Client) writeFrame(ctx context.Context, socketPath, dir string, frame any) error {
	payload, err := json.Marshal(frame)
	if err != nil {
		return fmt.Errorf("ccsock: encoding frame: %w", err)
	}
	if len(payload) >= maxFrameBytes {
		return fmt.Errorf("ccsock: frame is %d bytes, over the receiver's %d byte line limit", len(payload), maxFrameBytes)
	}

	token, err := c.resolveToken(socketPath, dir)
	if err != nil {
		return err
	}

	var line []byte
	if token != "" {
		auth, err := json.Marshal(authFrame{Type: "auth", Token: token})
		if err != nil {
			return fmt.Errorf("ccsock: encoding auth frame: %w", err)
		}
		line = append(append(line, auth...), '\n')
	}
	line = append(append(line, payload...), '\n')

	ctx, cancel := context.WithTimeout(ctx, c.timeout())
	defer cancel()

	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", socketPath)
	if err != nil {
		return fmt.Errorf("ccsock: connecting to %s: %w", socketPath, err)
	}
	defer conn.Close()

	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	if _, err := conn.Write(line); err != nil {
		return fmt.Errorf("ccsock: writing to %s: %w", socketPath, err)
	}

	unix, ok := conn.(*net.UnixConn)
	if !ok {
		return fmt.Errorf("ccsock: %s is not a unix socket", socketPath)
	}
	if runtime.GOOS == "darwin" {
		// Claude Code delays its own half-close on macOS, where closing
		// immediately after a write can cost the receiver the last frame. A
		// bare time.Sleep here would ignore both context cancellation and the
		// send deadline, so wait on whichever comes first instead.
		select {
		case <-time.After(150 * time.Millisecond):
		case <-ctx.Done():
			return fmt.Errorf("ccsock: sending to %s: %w", socketPath, ctx.Err())
		}
	}
	if err := unix.CloseWrite(); err != nil {
		return fmt.Errorf("ccsock: half-closing %s: %w", socketPath, err)
	}

	// The receiver closes once it has taken the frame. Waiting for that turns
	// a rejected connection, such as one dropped for a bad auth frame, into a
	// timeout rather than a silent success.
	if _, err := io.Copy(io.Discard, conn); err != nil && !errors.Is(err, net.ErrClosed) {
		return fmt.Errorf("ccsock: waiting for %s to close: %w", socketPath, err)
	}
	return nil
}

// resolveToken picks the auth token for a target: an explicit override first,
// then the token this process was handed for its own session, then the token
// the target published for peers.
func (c *Client) resolveToken(socketPath, dir string) (string, error) {
	if c.NoAuth {
		return "", nil
	}
	if c.Token != "" {
		return c.Token, nil
	}
	if self := SelfSocketPath(); self != "" && self == socketPath {
		if tok := SelfToken(); tok != "" {
			return tok, nil
		}
	}
	if dir != "" {
		// The session says where it registered, whatever account that is.
		if tok, err := lookupToken([]string{dir}, socketPath, deadOwner); err == nil && tok != "" {
			return tok, nil
		}
	}
	accounts, err := accountsOr(c.Accounts)
	if err != nil {
		return "", err
	}
	dirs := make([]string, len(accounts))
	for i, a := range accounts {
		dirs[i] = a.SessionsDir()
	}
	if dir != "" {
		// The session has no key of its own. One that a dead process left in
		// another account is not the session's, and an account that cannot be
		// read is no reason not to send.
		tok, _ := lookupToken(dirs, socketPath, liveOwner)
		return tok, nil
	}
	return lookupToken(dirs, socketPath, deadOwner)
}

// Probe reports whether something is listening on a socket path. It is the
// cheapest way to tell a live session from a stale registry entry.
func Probe(socketPath string, timeout time.Duration) bool {
	if timeout <= 0 {
		timeout = defaultProbeTimeout
	}
	conn, err := net.DialTimeout("unix", socketPath, timeout)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

// Send delivers a message using the default client. See Client.Send.
func Send(ctx context.Context, s Session, m Message) (string, error) {
	return defaultClient.Send(ctx, s, m)
}

// SendToPID delivers a message using the default client. See Client.SendToPID.
func SendToPID(ctx context.Context, pid int, m Message) (string, error) {
	return defaultClient.SendToPID(ctx, pid, m)
}

// SendToSessionID delivers a message using the default client.
// See Client.SendToSessionID.
func SendToSessionID(ctx context.Context, sessionID string, m Message) (string, error) {
	return defaultClient.SendToSessionID(ctx, sessionID, m)
}

// SendToName delivers a message using the default client. See Client.SendToName.
func SendToName(ctx context.Context, name string, m Message) (string, error) {
	return defaultClient.SendToName(ctx, name, m)
}

// SendToAddress delivers a message using the default client.
// See Client.SendToAddress.
func SendToAddress(ctx context.Context, addr string, m Message) (string, error) {
	return defaultClient.SendToAddress(ctx, addr, m)
}
