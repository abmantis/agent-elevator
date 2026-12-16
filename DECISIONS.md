# Decisions

Each decision is listed under the date it was made, newest first. "Rejected: not recorded" means the alternatives weren't written down at the time.

## 2026-12-16

### Program status for terminals (OSC 7501)

The dashboard reports `state=blocked:kind=permission` (`app=agent-elevator`, message "N requests waiting for approval") while a request is pending and not yet approved, and `state=idle` otherwise; it writes a report only when it changes, and clears it on exit. Terminals that support the Program Status Protocol, like Rex, flag the tab.

- Considerations: the message carries only the count, no agent text. Approved requests wait on the agent, not the user, so they don't count.
- Rejected: not recorded.

## 2026-12-14

### A wait ends successfully when the request is run with its code

When a request is run with its code (e.g. one the user gave the agent) while `request --wait` waits, the wait exits 0 and says so. The daemon marks its reply with `ran`.

- Considerations: being run isn't a failure of the request; the command's own result comes from `exec`. An exit status of 1 showed up as a failed background task in the agent.
- Rejected: telling agents to stop the wait before running `exec` with a code the user gave.

### Elevator icon

The dashboard header and the terminal window title show 🛗 before "Agent Elevator"; the previous title is saved on start and restored on exit. Notifications use `assets/agent-elevator.svg`, which the Nix package installs into the hicolor icon theme and passes to `notify-send` by path; other builds use the icon name `agent-elevator`.

- Rejected: not recorded.

## 2026-12-12

### Keyboard control of requests

`j` / `k` and the arrows select a request in the focused section (each section keeps its own selection; Past skips daemon notices). `v` views its script (`Esc` or `q` back); in Active, `a a` approves it and `d d` denies it. Line scrolling is left to the wheel and PgUp/PgDn. The first `a` or `d` asks to press it again, with no time limit; any other key cancels. A key press counts like a click on the selected request's button: only when that button is on screen and armed. `e` expands or collapses the focused section, replacing `a` / `p`. Buttons show their key: `[ (a)pprove ]`, `[ (d)eny ]`, `[ (v)iew ]`.

- Considerations: the selection is a request id, set only by the user's keys and cleared when the request leaves its section, so the agent can't put another request under it. Requiring the button on screen and armed keeps the mouse rules (1 s in place, re-armed when it moves or shows again).
- Rejected: `A` / `P` or keeping `p` for expanding; a time window for the second press; `r` for deny.

### Deny for requests that aren't waited

Every pending request shows `[ (d)eny ]` until it's approved, not only waited ones. `[ (a)pprove ]` stays for waited requests: it hands the code to the waiting agent.

- Considerations: denying only drops a request, like `elevator cancel`.
- Rejected: not recorded.

### Script requests, with a view of the whole script

`elevator request --script FILE` (`-` for stdin) sends the script's content; the daemon stores it and runs that copy. The script must start with `#!` and an absolute interpreter path. On exec, the daemon writes it to an unnamed file (`O_TMPFILE`, `0400`) and runs `INTERPRETER [ARG] /dev/fd/3`, the `#!` line split like the kernel does. No arguments to the script. The dashboard shows the first 4 lines and a `[ view ]` button that shows the whole script, with line numbers, in place of the sections, for pending, running and past requests.

- Considerations: running a script file (`sh script.sh`) lets the agent change it between approval and exec. An unnamed file is out of reach of the agent, even with a shared `/tmp`, and, unlike a pipe, can be read again (e.g. `uv run --script`). Parsing `#!` in the daemon, instead of exec'ing the file, works on `noexec` temp dirs. `[ view ]` needs no arming: it changes nothing, and hiding a request's Approve and Deny re-arms them.
- Rejected: not recorded.

## 2026-12-07

### Per-request TTL, capped by the daemon

`elevator request --ttl <duration>` sets how long a request stays redeemable (default 15 min). The daemon refuses a TTL above `--max-ttl` (default 24h) or below zero.

- Considerations: an agent may need the code later than 15 min (e.g. to run the command in an hour). The cap bounds how long a code can stay valid.
- Rejected: not recorded.

## 2026-11-30

### Approve and Deny buttons, for waited requests only

`elevator request --wait` keeps the connection open. While it waits, the dashboard shows `[ approve ]` and `[ deny ]` next to the code; otherwise the code is marked `(not waited)`. Mouse only. Buttons take clicks only once they've been in the same place for 1 s, and re-arm when they move. Refused when the daemon has no dashboard. If the client goes away, the request stays pending and the code still works.

- Considerations: the agent could time a request, or move one, so a new button lands under the user's cursor. Deny lets a waiting agent get an answer instead of hanging until expiry.
- Rejected:
  - `elevator exec <id>` without a code that blocks until approved; `request` blocking by default. `request --wait` keeps exec unchanged.
  - Approve in notifications: any unsandboxed process on the session bus could click it. Today such a process can click Copy code but still needs the clipboard to read the code.
  - Keyboard approve: needs a "selected entry" concept the dashboard doesn't have.
  - Two-step approve → confirm, instead of the 1 s arm delay.

### Approve hands the code to the waiting agent

On Approve, the daemon sends the code on the waiting connection; the agent then runs `elevator exec <id> <code>`. The dashboard shows the request as APPROVED until then.

- Considerations: Approve becomes the same as the user giving the code, and exec stays the only path that runs a command.
- Rejected: running the command and streaming its output on the waiting connection (the first version of the buttons).

### Output stall limit instead of a run time limit

Commands have no time limit. The process group is killed if the client disconnects or stops reading output for 1 min.

- Considerations: an agent's tool timeout or Ctrl-C closes the client, which kills the command.
- Rejected: a fixed run time limit (`--timeout`, 10 min, then 15 min; exit code 124).

### Terminal dashboard

In a foreground terminal, the daemon shows a full-screen dashboard (Active and Past sections, mouse, stdlib only). Without one, it prints a line log.

- Considerations: keeps the single stdlib-only binary.
- Rejected: not recorded.

## 2026-11-27

### Code expiry of 15 minutes

- Rejected: 5 minutes.

### No controlling terminal

Commands run in their own session, without a controlling terminal.

- Considerations: otherwise a prompt that opens `/dev/tty` reaches the daemon's terminal. Without one, it fails.

## 2026-11-26

### Cancel without a code

`elevator cancel <id>` drops a pending request.

- Considerations: cancelling only reduces what runs, so it needs no code and doesn't count as a wrong code.

### Copy code button in notifications

The notification has a `Copy code` action that runs `wl-copy --sensitive` with the code on stdin. Once the request is no longer pending, or the daemon stops, notify-send gets SIGINT, which closes the notification; a late click copies nothing.

- Considerations: stdin keeps the code out of argv; `--sensitive` asks clipboard managers to keep it out of their history. Clicking it counts as approving, since anything that can read the clipboard can use the code.

## 2026-11-25

### Same-user elevation gated by a one-time code

The agent asks; the daemon, outside the sandbox, shows a code in its terminal; the user gives it to the agent through chat. Commands run as the same user.

- Considerations: the code must come through a channel the agent can't see. The firejail profile closes the others: display (screenshots), session bus (notification history), tmux/screen sockets (`x11 none`, `dbus-user none`, `private-tmp`, default seccomp and pid namespace).
- Rejected: root / sudo (out of scope).

### Single static Go binary

One binary (`CGO_ENABLED=0`, stdlib only) with daemon and client subcommands. Nix bakes in the `notify-send` and `wl-copy` paths with `-ldflags -X`.

- Considerations: the client runs inside the sandbox on its own.
- Rejected: a Nix wrapper script, which would stop the client being a standalone static binary.

### Pathname Unix socket, same uid only

Socket at `$XDG_RUNTIME_DIR/agent-elevator/sock` (dir `0700`, socket `0600`). Peers are checked with `SO_PEERCRED`; only the daemon's uid is accepted. Newline-delimited JSON, one connection per command.

- Considerations: a pathname socket works with firejail `--net=none`. `SO_PEERCRED` gives the host pid even across firejail's pid namespace, for showing who asked.
- Rejected: an abstract socket, which belongs to the network namespace and isn't reachable with `--net=none`.

### Code limits and a global failure budget

4-digit code from `crypto/rand`, bound to one request, single use. 3 wrong codes drop the request. 5 wrong codes in total disable exec until the daemon restarts. Codes are never written to logs or files.

- Considerations: an agent could open many requests and guess 3 times on each.
- Rejected: a per-request limit alone.

### Run the command stored at request time

Exec only sends the id and code. The daemon runs the argv stored with the request, without a shell, with its own environment (nothing from the agent), stdin from `/dev/null`, in its own process group.

- Considerations: what runs is exactly what the user saw when approving.
- Rejected: exec carrying the command; running through a shell; passing the agent's environment.

### Escape agent-controlled text

argv, cwd, reason, process names and errors are escaped before display: control chars, bidi/format chars, invalid UTF-8.

- Considerations: the agent could otherwise hide or rewrite text in the user's terminal.

### No code in notifications by default

Notifications show the reason (title), command and request id. `--notify-code` adds the code.

- Considerations: anything with session bus access can read notifications.

### Warnings, not blocks

The prompt flags shell `-c`, inline interpreter code, obfuscation (`base64`, `eval`, download piped into an interpreter), user-writable scripts and args, project runners in a writable cwd, and a cwd that differs from the requester's.

- Considerations: files the agent can write may change between approval and exec. Writable-by-user over-approximates writable-from-sandbox. The user still reads the command.
- Rejected: not recorded.
