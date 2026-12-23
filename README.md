# claude-code-socket-transport

A Go library for delivering a message into a running Claude Code session over
that session's Unix domain socket.

This is for programs that are not Claude. A Claude Code session already has
`SendMessage` and `ListAgents` built into its harness and needs nothing from
this package. What has no way in is everything else on the machine: a CI runner
that wants to tell the session its build went red, a file watcher, a deploy
script, a systemd unit, a monitoring daemon. This package gives those a way to
put a message in front of a session.

Claude Code sessions on macOS and Linux each bind an inbox socket and speak a
small newline-delimited JSON protocol on it. Anthropic documents that a script
can post into a session that way, but not the frame format, the discovery files,
or the auth-key layout. This package implements all of it, so a Go program can
address a session by session ID, PID, name, or socket path and have its message
appear in that session's conversation exactly as one from another Claude.

```go
msgID, err := ccsock.SendToSessionID(ctx, "0dd4b9a6-0000-4000-8000-000000000000",
    ccsock.Message{
        Text:     "The schema migration finished. Rebasing on main is safe now.",
        FromName: "deploy-bot",
    })
```

Two version numbers matter and they are not the same one. Cross-session
messaging exists from Claude Code v2.1.224, which is the floor for a session to
bind an inbox at all. The protocol implemented here was read out of v2.1.233
and verified against it; earlier versions in that range are untested. Runs on
macOS and Linux, including WSL 2. Native Windows has no cross-session
messaging. The package itself still builds under `GOOS=windows`, for a caller
that only sends; `Listen` refuses there outright, since Windows has no
standard-library way to verify the socket directory's ownership, and binding
without that guarantee would defeat the point of the check.

## Install

```
go get github.com/PeterSR/claude-code-socket-transport
```

### Upgrading from 0.4.0

What a program uses of this package has not changed. It needs v0.6.0 of the
[claude-code-multi-account library](https://github.com/PeterSR/claude-code-multi-account-spec).
A program that uses both has to upgrade both at once: 0.4.0 does not compile with v0.6.0. That library has its own list of
[what to change](https://github.com/PeterSR/claude-code-multi-account-spec/blob/v0.6.0/CHANGELOG.md).

`shim.Pool` has a new method, `SetAccounts`, for a change of the accounts while it runs.

### Upgrading from 0.3.0

0.4.0 needs v0.5.0 of the
[claude-code-multi-account library](https://github.com/PeterSR/claude-code-multi-account-spec).
A program that uses both has to upgrade both at once: 0.3.0 does not compile with
v0.5.0, and 0.4.0 does not compile with an older one. Calls of the program's own
to `multiaccount.SelectAccounts` need a third argument, `multiaccount.DetectOptions{}`.

No function or type of this package has changed. What `Accounts()` returns has:

- It can return accounts together with an error, when one cannot be read or a
  directory cannot be listed. Report the error and go on with the list. Code that
  stops at the error loses the accounts that were found.
- The list can be empty, on a machine without Claude Code. `default` is in it only
  when `~/.claude` has been used.
- `Name` can be empty for more accounts than before. Show `ConfigDir` then.
- `~/.claude-<name>` is listed once Claude Code has run on it, and `$CLAUDE_CONFIG_DIR`
  only when the directory exists.

`shim.NewPool` accepts an empty `Options.Accounts` and starts no shims then. It was an
error before.

## Usage

### Find sessions

`ListSessions` reads the on-disk registry every session writes itself into.
Entries can outlive the process that wrote them, so check `Reachable` before
trusting one.

```go
sessions, err := ccsock.ListSessions()
for _, s := range sessions {
    if s.Reachable(250 * time.Millisecond) {
        fmt.Println(s.PID, s.Name, s.SessionID, s.CWD, s.Address())
    }
}
```

`FindByPID`, `FindBySessionID`, and `FindByName` do the lookup for you. A
session ID survives a resume onto a new PID and names are not unique, so both
prefer the reachable entry and return `ErrAmbiguous` rather than guess between
two live candidates.

### Several accounts

A Claude Code account is a config directory of its own, and its sessions
register there. The functions above read one directory: `$CLAUDE_CONFIG_DIR`, or
`~/.claude`. To see the sessions of every account, or some of them, say which:

```go
accounts, err := ccsock.Accounts()                    // every account
accounts, err = ccsock.Accounts("work", "personal")   // or these

sessions, err := ccsock.ListSessionsIn(accounts)
for _, s := range sessions {
    fmt.Println(s.Account.Name, s.PID, s.Name)
}

client := &ccsock.Client{Accounts: accounts}
msgID, err := client.SendToName(ctx, "api-worker", msg)
```

`Accounts` finds them as the
[claude-code-multi-account spec](https://github.com/PeterSR/claude-code-multi-account-spec)
describes: `~/.claude` is `default`, and `~/.claude-work` is `work` once Claude Code has
run on it. Two names for the same directory count once. The list is empty on a machine
without Claude Code, and `default` need not be in it. `Account.Name` is empty for a
directory without a name; show `Account.ConfigDir` then.

When an account is there but cannot be read, `Accounts()` returns the others together
with an error that names it. Report the error and go on with the list, unless you need
every account.

A name is a local alias. `Account.Login` holds Claude Code's own account and
organization ids, so compare that to tell whether two directories, or accounts on
two machines, are the same login. It is the zero value when nobody is signed in.
Names can also be changed. When the account has a fixed home, `Account.Home` is its
id, which stays the same and which `Accounts` accepts too, so store that one.

A session's inbox token is stored in its own account. The client finds it there
when it is given the `Session`, or has the account in `Client.Accounts`.
`LookupToken` still reads one directory.

`ListSessionsIn` returns every entry on disk. An agent shown to two accounts by the
`shim` package has one in each, and a PID that is in use again can still have an entry
of its earlier process. `OnePerProcess` leaves one for each process. Lookups by
name or session id already do that.

### Verifying a remembered PID

`FindByPID` trusts the registry: whatever is registered under that PID comes
back, even though a PID can be recycled onto an unrelated process once the
session that owned it exits. A caller that keeps its own long-lived record of
sessions should verify the entry before trusting it, and which key to verify on
depends on where the record came from.

If you hold a session ID that came from the session itself, such as a hook
reading it out of its own environment, verify on that:

```go
s, err := ccsock.FindByPIDForSession(4242, "0dd4b9a6-0000-4000-8000-000000000000")
// err wraps ErrNotFound if pid 4242 is now a different session, or none at all
```

If you hold a session ID from a registry of your own, verify on the process
instead:

```go
tok, _ := ccsock.ProcessStartToken(4242)         // when you first record it
s, err := ccsock.FindByPIDForProcess(4242, tok)  // when you come back to it
```

The difference matters. A `/clear` mints a fresh session ID for a session that
keeps running, and Claude Code writes the new one to its registry immediately,
so an ID you recorded earlier can disagree with the registry for a session that
is alive and reachable. Verifying on the session ID would refuse to deliver to
it. The process start token does not drift that way: it is stable for the life
of the process, which is exactly the property a cross-registry join key needs.

`Session.Verify` and `Session.MatchesProcess` are those two checks by
themselves, pure comparisons that prove nothing about liveness; `Running` and
`Reachable` are for that.

### Send

```go
client := &ccsock.Client{Timeout: 5 * time.Second}

msgID, err := client.SendToPID(ctx, 4242, ccsock.Message{
    Text:     "CI went red on main, hold off on merging.",
    Priority: ccsock.PriorityNext,
    FromName: "ci-watcher",
})
```

When you target a session found through the registry, the client stamps the
message with that session's ID, and the receiver drops it on a mismatch. A
registry entry that has gone stale therefore cannot misdeliver your message to
whatever now listens on that path.

To skip the registry entirely, pass the address from `/status`'s `Peer address`
row or from `$CLAUDE_CODE_MESSAGING_SOCKET`:

```go
msgID, err := client.SendToAddress(ctx, "uds:/run/user/1000/cc-socks/4242.sock", msg)
```

A nil error means the receiver took the frame off the socket, not that Claude
saw it. What happens next is the receiving session's decision, and it can hold
the message for its user's approval or drop it. The API cannot tell you which
synchronously, because the answer arrives later on a separate connection. If
you need it, give the message a return address and listen:

```go
inbox, _ := ccsock.Listen(ccsock.InboxConfig{
    OnReceipt: func(r ccsock.Receipt) { log.Println(r.OrigMsgID, r.Status) },
})
defer inbox.Close()

msgID, err := client.SendToPID(ctx, 4242, ccsock.Message{Text: "build is green", From: inbox.Address()})
```

See [Receipts](#receipts) for what the statuses mean.

### Attribution

Set `Message.FromName` and the text is wrapped in the same envelope Claude Code
uses between sessions, so the message shows up under that name in the receiving
conversation. Leave it empty and the text goes unwrapped, arriving from an
unnamed peer.

Set `Message.From` to a reply address so the receiving Claude can answer. Inside
a Claude Code session, `SelfAddress()` returns the right value. From a standalone
program, an `Inbox` provides one. `From` must be a well-formed `uds:` address;
a send with anything else, such as a bare filesystem path, fails before it
reaches the socket. `Address` renders a socket path into that form.

### Receipts

Sending is one-way. If you want to know what became of a message, bind an
`Inbox` and use its address as `Message.From`. The receiving session reports back
over the same protocol when it holds, denies, expires, or later delivers your
message.

```go
inbox, err := ccsock.Listen(ccsock.InboxConfig{
    OnReceipt: func(r ccsock.Receipt) {
        log.Printf("%s: %s (%s)", r.OrigMsgID, r.Status, r.Reason)
    },
})
defer inbox.Close()

msgID, err := client.SendToName(ctx, "api-worker", ccsock.Message{
    Text: "deploy finished",
    From: inbox.Address(),
})
```

Callbacks are set through `InboxConfig` and passed to `Listen`, not assigned on
the `Inbox` afterward: they run on the connection goroutine as frames arrive, so
wiring them up after `Listen` returns would race the accept loop. `OnMessage` is
optional; leave it nil if you only care about receipts.

An `Inbox` is passive. It is not a Claude Code session: it does not register
itself, and it will not appear in another session's agent list. A receiving
session only sends receipts to an address inside its own socket namespace, which
is why `Listen` binds beside the real sockets rather than anywhere you like.
For the same reason, `Listen` refuses to bind at all when that directory is not
one we own with no group or world access, since anything looser would let
another local user replace the socket and forge receipts.

### Show your own agents in ListAgents

Package `shim` goes the other way: it makes an agent that is not a Claude
Code session show up in every session's native ListAgents, under its own
name, and lets those sessions message it with their native SendMessage. Each
agent gets a small child process (a shim) that binds a socket and registers
itself as a session would; a `Pool` keeps one running per agent and hands
you what sessions send them.

```go
pool, err := shim.NewPool(shim.Options{
    Args:      func(name, cwd string) []string { return []string{"shim", name, cwd} },
    OnMessage: func(m shim.Inbound) { log.Printf("%s got %q from %s", m.Shim, m.Body, m.FromName) },
})
if err != nil {
    log.Fatal(err)
}
defer pool.Close()
pool.Reconcile([]shim.Spec{{Name: "build-bot", CWD: "/srv/ci", Status: "idle"}})
```

Your program also runs the shims: when started with the arguments `Args`
builds, it must call `shim.Run` before anything else. A `Spec` can carry the
agent's status and start time, which ListAgents shows, and a Remote Control
id, which makes Claude Code show the shim in place of that session's Remote
Control row. `Options.Accounts` shows the shims to the sessions of several
accounts; pass the same accounts to `shim.SweepIn`. On a machine without Claude Code
that list is empty and the pool starts no shims. When the list can change while the
program runs, call `ccsock.Accounts` again now and then and give the result to
`pool.SetAccounts` before `Reconcile`: running shims move without a new address.
`Options.Max` caps the number of shims (zero means no cap), and
`shim.Sweep`, called at startup, removes registry entries left by the shims of
an owner that was killed. `ParseEnvelope` unwraps the envelope around a message
received from a session's native SendMessage.

### CLI

`cmd/cc-send` exercises the library from a shell.

```
go build ./cmd/cc-send

./cc-send list
./cc-send send --session 0dd4b9a6-… "the migration finished"
./cc-send send --pid 4242 --name-as deploy-bot "build is green"
./cc-send rename --pid 4242 api-worker
./cc-send self
./cc-send list --account all

# --wait-receipt binds a temporary inbox, uses it as the return address, and
# reports for 30s whether the session held, denied, expired, or delivered it
./cc-send send --to uds:/run/user/1000/cc-socks/4242.sock "hello" --wait-receipt 30s
```

`send` prints the bare message ID on stdout and nothing else, so it pipes.

Flags have to come before the message text; anything after them is joined into
the text verbatim, so a message that starts with a dash needs `--` to stop flag
parsing: `cc-send send --pid 4242 -- "-starts-with-a-dash"`.

`send`'s exit code tells a script what happened, not just whether the process
ran:

| Code | Meaning |
| --- | --- |
| 0 | Sent, and, with `--wait-receipt`, delivered or acknowledged |
| 1 | Usage error or send failure |
| 2 | The receiving session denied the message, or a held message expired |
| 3 | `--wait-receipt` elapsed with no terminal receipt |

## The protocol

Everything below is reverse-engineered from the Claude Code binary (v2.1.233)
and confirmed against a live session. It is not a public interface and can
change in any release.

### The socket

Each session binds `<base>/cc-socks/<pid>.sock`, mode `0600`, in a directory it
insists is `0700` and owned by you; this package's own `Listen` checks the same
thing before it binds, and refuses rather than accepting a looser directory.
`<base>` is `$XDG_RUNTIME_DIR`, or `$CLAUDE_CODE_TMPDIR` when that is unset, or
the system temp directory when neither is. If the resulting path would exceed
103 bytes it falls back instead to `/tmp/cc-socks-<uid>/<pid>.sock`, or to
`$PREFIX/tmp` under Termux. A session exports its own path as
`CLAUDE_CODE_MESSAGING_SOCKET` to hooks and Bash commands, and shows it in
`/status` as `Peer address`, prefixed `uds:`.

In a `uds:` address every byte outside `A-Za-z0-9:_/.\-` is percent-encoded.

### Frames

The client opens the socket, writes one JSON object per line, and half-closes.
The receiver reads line by line and drops the connection if 1 MiB arrives
without a newline.

An optional auth frame comes first:

```json
{"type":"auth","token":"0123456789abcdef0123456789abcdef"}
```

Then the message:

```json
{"msgV":1,"msg_id":"<uuid>","type":"user","message":{"role":"user","content":"hello"},"priority":"next","from":"uds:/run/user/1000/cc-socks/4242.sock","session_id":"<uuid>"}
```

Only `type` and a non-empty string `message.content` are load-bearing. The rest:

| Field | Meaning |
| --- | --- |
| `priority` | `now`, `next` (default), or `later`. A `now` frame is handled off the ordered processing chain and can overtake earlier frames from the same sender. It does not bypass inbound controls. |
| `session_id` | Checked against the receiver's own session ID; a mismatch drops the message. Guards against a recycled PID or a reused socket path. |
| `from` | Reply address, in `uds:` form. Needed for receipts and for the receiving Claude to answer. |
| `msg_id` | UUID correlating the message with its receipts. |
| `uuid` | Identifies the queued input on the receiving side. |
| `msgV` | Protocol version, currently `1`. |

Control frames use the same connection:

```json
{"msgV":1,"msg_id":"<uuid>","type":"control","action":"rename","name":"api-worker"}
```

and receipts come back as:

```json
{"type":"control","action":"peer_message_status","status":"held","orig_msg_id":"<uuid>","from":"uds:…","reason":"…"}
```

with `status` one of `held`, `denied`, `expired`, `delivered`.

### Auth

Auth is optional on macOS and Linux and required only on native Windows, where
cross-session messaging does not run anyway. It is worth sending regardless,
because the token tells the receiver which class the sender belongs to, and an
unclassed sender gets held for approval by a session running in
`bypassPermissions` mode.

When a session binds its inbox it writes
`<config>/sessions/<pid>.<sha256(socket path)>.key`, mode `0600`, containing:

```json
{"peerToken":"<32 hex>","procStart":"<kernel start token>"}
```

`<config>` is `$CLAUDE_CONFIG_DIR` or `~/.claude`. The hash is over the resolved
absolute socket path; a path containing a `..` segment is refused rather than
cleaned. `procStart` is field 22 of `/proc/<pid>/stat` on Linux and the `ps
-o lstart=` string on macOS, and it separates a live owner from a recycled PID.
`LookupToken` reads that file; when several name the same socket it ranks them
the way Claude Code does and takes the best-corroborated one. `ProcessStartToken`
exposes the same platform-specific computation for a caller building its own
comparable record, such as a `(pid, procStart)` pair to check a PID against
later; it errors on a platform, such as Windows, where the token cannot be
read.

A process posting to *its own* session's socket instead uses the token it was
handed in `CLAUDE_CODE_MESSAGING_TOKEN`, which identifies it as that session's
own child. The client picks this automatically when the target socket is the one
in `CLAUDE_CODE_MESSAGING_SOCKET`.

The receiver also reads the sender's PID off the socket credentials and, on
Linux, walks its ancestry to recognize its own children. Nothing on the client
side affects this.

### The session registry

Each session maintains `<config>/sessions/<pid>.json` and rewrites it as things
change. The fields this package models are on `Session`; the rest stay in
`Session.Raw`. The file is written by the session, so it can describe a process
that has since exited. `Running` checks the PID and `Reachable` connects to the
socket, which is the check Claude Code itself trusts.

`sessionId` is the session's current ID, not a stable identifier for the
process: a `/clear` mints a new one and the session rewrites the file with it,
while the PID and `procStart` stay put. It is the field that looks like an
identity, so it is the one an external registry reaches for first, and the
breakage only shows up once somebody clears a long-running session. Key a
cross-registry join on `procStart` instead; see `FindByPIDForProcess`.

### Attribution envelope

`FromName` wraps the text as:

```
<cross-session-message from="uds:…" from-name="deploy-bot">
body text
</cross-session-message>
```

The receiver re-serializes what it parses and compares it against what arrived,
so attribute order and spacing have to be exact. A closing tag inside the body
is escaped, so a message body cannot forge the end of its own envelope and claim
a different sender.

## What this does not do

- **Reach sessions on other machines or on the web.** Those go through
  Anthropic's servers over Remote Control. This package is local sockets only.
- **Read a conversation.** The socket is write-only from a peer's side. Nothing
  comes back except delivery receipts.
- **Bypass the receiver's controls.** `crossSessionInbound` and the
  permission-mode defaults apply to everything you send. A session set to
  `refuse` silently drops your message and reports nothing.
- **Guarantee delivery.** Claude Code rate-limits repeated messages per sender,
  drops identical repeats arriving close together, and caps undelivered accepted
  messages at 50 per session.

## Prior art

Several projects connect Claude Code sessions to each other. As far as I can
tell none of them speak Claude Code's own inbox socket: each builds a parallel
transport alongside it and needs cooperating code running inside every session.
That is the difference in one line. This package talks to a stock session that
knows nothing about it, which is what lets a program that is not Claude, and
was never launched by Claude, get a message in front of one.

- [yilunzhang/claude-code-inter-session](https://github.com/yilunzhang/claude-code-inter-session)
  (Python) runs a local WebSocket bus and delivers over Claude Code's `Monitor`
  tool, so latency is milliseconds with no polling. Every participating session
  has to connect to the bus.
- [PatilShreyas/claude-code-session-bridge](https://github.com/PatilShreyas/claude-code-session-bridge)
  (Shell) is a Claude Code plugin that passes messages through files under
  `~/.claude/session-bridge/`, with a listen script polling every three seconds.
  It is built for a request-and-answer exchange between two repos.
- [Jesse-njx/dsh-crosstalk](https://github.com/Jesse-njx/dsh-crosstalk)
  (TypeScript) is not for Claude Code at all. It ports the `ListAgents` and
  `SendMessage` model onto another harness, over a heartbeat registry of files.
  Useful as a second reading of the same design.

On the Go side, [lancekrogers/claude-code-go](https://github.com/lancekrogers/claude-code-go)
and [ProjAnvil/claude-agent-sdk-golang](https://github.com/ProjAnvil/claude-agent-sdk-golang)
are SDKs for launching and driving Claude from Go. They start a session and own
it. This package does the opposite: it addresses a session someone else already
started and is sitting in front of.

The feature itself is
[documented by Anthropic](https://code.claude.com/docs/en/cross-session-messaging),
including the fact that a script can post to a session's socket. The frame
format, the registry files, and the auth-key layout are not documented; that
part is read out of the binary.

## Stability

The wire format, the registry files, and the key-file layout are Claude Code
internals with no compatibility promise, and a Claude Code release can change
them without notice. `Session.PeerProtocol` carries the peer protocol version a
session advertises; this package targets `1`, as read out of v2.1.233.

## License

MIT
