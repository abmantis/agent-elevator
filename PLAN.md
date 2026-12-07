# Agent Elevator – Plan

Lets sandboxed agents (firejail) run commands outside their sandbox, as the same user (not root), gated by a one-time code the user reads from a channel the agent can't see.

## Flow

1. Agent: `elevator request [--ttl DURATION] [--reason TEXT] [--cwd DIR] -- argv...` → prints request id, exits.
2. Daemon (outside sandbox): shows request + 4-digit code in its terminal, sends a desktop notification.
3. User gives the code to the agent via chat.
4. Agent: `elevator exec <id> <code>` → daemon runs the stored command, streams stdout/stderr live, client exits with the command's exit code.

Or, with `elevator request --wait`, step 3 becomes: the client keeps the connection open, the user clicks Approve in the dashboard, and the daemon sends the code on that connection. The agent then runs exec as usual. If the client goes away first, the request stays pending and the code still works.

The agent can drop a pending request with `elevator cancel <id>`. No code needed: cancelling only reduces what runs, and doesn't count as a wrong code.

## Components

Single static Go binary (`CGO_ENABLED=0`, stdlib only), subcommands:

- `elevator daemon` – foreground, runs in a user terminal outside the sandbox.
- `elevator request` / `elevator exec` / `elevator cancel` – client, runs inside the sandbox.

Socket: `$XDG_RUNTIME_DIR/agent-elevator/sock` (pathname socket, dir `0700`, socket `0600`). Override with `AGENT_ELEVATOR_SOCKET`.

## Protocol

Newline-delimited JSON over `SOCK_STREAM`, one connection per command.

Requests:
- `{"op":"request","argv":[...],"cwd":"...","reason":"...","ttl":N}` → `{"ok":true,"id":"..."}` or `{"ok":false,"error":"..."}`
  - `ttl` (optional): seconds the request stays redeemable; 0 or absent means the default (15 min). Refused if negative or above the daemon's `--max-ttl` (default 24h).
  - With `"wait":true`, after the response the connection stays open until the user approves in the dashboard, then `{"ok":true,"id":"...","code":"1234"}`. If the request is dropped instead (denied, expired, cancelled, revoked, run with its code), `{"ok":false,"error":"request <why>"}`. Refused when the daemon has no dashboard.
- `{"op":"cancel","id":"..."}` → `{"ok":true,"id":"..."}` or `{"ok":false,"error":"..."}`
- `{"op":"exec","id":"...","code":"1234"}` → stream of:
  - `{"t":"out","d":"<base64>"}`
  - `{"t":"err","d":"<base64>"}`
  - `{"t":"exit","code":N}` (or `{"t":"error","error":"..."}`)

## Daemon behavior

- Pending request store: id, argv, cwd, reason, peer info, code, created_at, failed attempts.
- Peer info via `SO_PEERCRED` (host pid even across firejail pid ns): uid, pid, `/proc/<pid>/cmdline`, `/proc/<pid>/cwd`, firejail sandbox name if detectable.
- Only peers with the daemon's uid are accepted.
- Request validation: non-empty argv; cwd must be absolute and an existing directory on the host.
- Code: `crypto/rand`, 4 digits, bound to request id, single use, TTL 15 min (or the request's `ttl`, up to `--max-ttl`), max 3 wrong attempts → request deleted.
- Global failure budget: 5 wrong codes in total → exec disabled until daemon restart. Without it, an agent could open many requests and guess 3 times on each.
- Terminal display: full argv (shell-quoted), cwd, reason, peer info, code, warnings. Log view text: "Only share this code if you want to run this command."
- In a foreground terminal: a full-screen dashboard (stdlib only, alternate screen, SGR mouse) with Active (pending + running) and Past sections, each expandable to the full window. Active fields are wrapped, never truncated. Otherwise a line log.
- While a `request --wait` client waits on a pending request, it has mouse buttons next to the code: Approve (sends the code to the waiting client; the request then shows APPROVED until the agent runs exec), and Deny (drops the request). Otherwise the code is marked "(not waited)". Buttons take clicks only once they've been in the same place for 1 s (dim until then), so the agent can't time a request or move one under the user's cursor. Button actions run outside the dashboard lock (the server calls back into the view).
- All agent-controlled text (argv, cwd, reason, process names, errors) is escaped before display: control chars, bidi/format chars, invalid UTF-8.
- Notification via `notify-send`: title is the reason; body is the command, then the request id. No code unless `--notify-code`.
- Notification has a `Copy code` action (`Copy 1234` with `--notify-code`) that runs `wl-copy --sensitive` with the code on stdin. notify-send waits for the click; once the request is no longer pending (run, denied, cancelled, expired, revoked) or the daemon stops, it gets SIGINT, which closes the notification. A late click copies nothing.
- Never write codes to logs/files.

## Execution

- Runs the argv stored at request time; exec only sends id + code.
- No shell; argv exec'd directly.
- Env: daemon's own environment, nothing from the agent.
- stdin = `/dev/null`; own session (no controlling terminal) and process group.
- No run time limit.
- Client disconnect (agent tool timeout / Ctrl-C) → kill process group.
- Client stops reading output for 1 min (write blocked) → kill process group.
- Daemon shutdown (SIGINT/SIGTERM) → kill running process groups.
- `elevator exec` exit code: the command's own (128+signal if killed), 125 for elevator errors.

## Warnings shown in prompt

- `sh -c` / `bash -c` / other shell interpreters with `-c`.
- Inline code for interpreters (`python -c`, `perl -e`, `node -e`, ...).
- For inline code: `base64`, `eval`, download piped into an interpreter.
- Executable or args that are files writable by the user (`./script.sh`, `python main.py`): agent may modify them between approval and exec (TOCTOU). Writable-by-user over-approximates writable-from-sandbox.
- Project runners (`make`, `npm`, `cargo`, `nix`, ...) in a writable cwd: same TOCTOU risk via Makefile, package.json, etc.
- cwd differs from requester's `/proc/<pid>/cwd` (e.g. firejail `private`/`private-tmp`, or `--cwd`).

## Firejail requirements (agent profile)

- `protocol unix,...` (seccomp must allow AF_UNIX).
- `noblacklist ${RUNUSER}/agent-elevator`, `whitelist ${RUNUSER}/agent-elevator`, `read-only ${RUNUSER}/agent-elevator`.
- `--net=none` OK (pathname socket).
- Close code-leak paths:
  - no X11/Wayland access (`x11 none`, no wayland socket) – else screenshots.
  - `dbus-user none` – else notification history readable.
  - `private-tmp` – hide tmux/screen sockets if daemon runs in tmux.
  - keep default seccomp (blocks ptrace) and pid namespace.

Example snippet: `examples/agent-elevator.inc`.

## Nix

- `flake.nix`: `packages.default` via `buildGoModule` (`vendorHash = null`, `CGO_ENABLED=0`); `notify-send` and `wl-copy` paths baked in via `-ldflags -X` (no wrapper script, so the client stays a standalone static binary); `devShells.default` with `go`, `gopls`, `libnotify`, `wl-clipboard`.

## Out of scope (v1)

- Root / sudo.
- Detach/reattach for long-running commands.
- MCP frontend.
