# Agent Elevator

Lets sandboxed agents run commands outside their sandbox, as your user (not root), once you approve each command by handing the agent a one-time code, or by clicking Approve in the daemon's dashboard.

1. The agent runs `elevator request -- some command`.
2. The daemon, in a terminal the agent can't see, shows the command, where it came from, warnings, and a 4-digit code. A desktop notification tells you a request is waiting.
3. If you want the command to run, you give the agent the code.
4. The agent runs `elevator exec <id> <code>`. The daemon runs the command it stored at request time and streams the output back.

To run a script, the agent runs `elevator request --script FILE` (or `--script -` to read it from stdin) instead. The daemon stores the script's content and runs that copy, so changing the file after you approved changes nothing.

With `elevator request --wait`, the agent waits instead, and you click **Approve** in the dashboard: the daemon hands the code to the waiting request, and the agent runs `elevator exec` with it. No code to copy. If the wait is interrupted (e.g. the agent's tool call times out), the request stays pending and the code still works. If the agent runs the request with the code (e.g. one you gave it) while waiting, the wait ends successfully.

## Install

```nix
# flake inputs
agent-elevator.url = "github:abmantis/agent-elevator";

# packages
agent-elevator.packages.${system}.default
```

Or try it: `nix run github:abmantis/agent-elevator -- daemon`.

## Run the daemon

Outside the sandbox, in a terminal the agents can't read:

```
elevator daemon [--no-notify] [--notify-code] [--max-ttl DURATION]
```

`--max-ttl` is the longest `--ttl` a request may ask for (default `24h`).

The socket is `$XDG_RUNTIME_DIR/agent-elevator/sock` (override with `AGENT_ELEVATOR_SOCKET`, on both sides).

In a terminal, the daemon shows a dashboard: **Active** (pending requests, each with its code after the command, and running commands) on top, **Past** below. A script request shows its first lines; `[ (v)iew ]` shows the whole script, with line numbers, until you press `Esc` or `q` or click `[ close ]`. `[ (d)eny ]` next to the code drops the request. While the agent waits (`request --wait`), `[ (a)pprove ]` hands the agent the code (the request then shows APPROVED until the agent runs it); otherwise the code is marked `(not waited)`. Click a section's `[ expand ]` button (or press `e`) to make it fill the window, and `[ collapse ]` (or `Esc`) to go back. `j` / `k` (or the arrows) select a request in the focused section; then `v` views its script and, in Active, `a a` approves it and `d d` denies it, like its buttons (only once they're on screen and armed). Scroll with the mouse wheel or PgUp/PgDn, jump to the next or previous request with `n` / `N` and to the top or end with `g` / `G`; `Tab` switches the section the keys act on. Hold Shift to select text. On exit it prints the past requests. Without a terminal (e.g. output redirected), it prints a log instead.

The dashboard reports its status with the [Program Status Protocol](https://www.superlogical.com/rex/docs/build/program-status) (OSC 7501), so terminals that support it, like Rex, flag its tab while a request waits for you.

Each request also sends a desktop notification with a **Copy code** button that puts the code on the Wayland clipboard, ready to paste into the agent's chat.

## Sandbox setup (firejail)

Include [examples/agent-elevator.inc](examples/agent-elevator.inc) in the agent's firejail profile. It exposes the socket directory read-only and closes the ways the agent could read the code: the display (screenshots), the session bus (notification history), and tmux/screen sockets.

## Agent instructions

Add something like this to the agent's instructions:

```markdown
To run a command outside the sandbox, use `elevator request --wait [--cwd <dir>] --reason "<why>" -- <command> [args...]`.
The command runs in the current directory, or in `--cwd` if given. Prefer using `--cwd` over `cd` or `git -C`.
It waits for the user to approve it, then prints the `elevator exec <id> <code>` command to run it.
Keep its full output: don't filter or discard it. It starts with the request id, which you need to run or cancel the request.
Run the request in the background if you can, so the user can keep talking to you while it waits.
If the user gives you a 4-digit code instead, or the wait gets interrupted, run `elevator exec <id> <code>` (ask the user for the code if needed).
If you no longer need a pending request, run `elevator cancel <id>`.
A request expires after 15 minutes. If you need the code later (e.g. to run the command in an hour), add `--ttl <duration>` (e.g. `--ttl 2h`).
The command runs without a shell; wrap it in `sh -c '...'` only if you need shell features.
To run a script, use `elevator request --wait [--cwd <dir>] --reason "<why>" --script <file>` (or `--script -` with the script on stdin) instead of running a script file. It must start with a `#!` line with an absolute path, e.g. `#!/usr/bin/env bash`.
```

## Security model

- The code is the approval. It's bound to one request, single use, expires after 15 minutes (or the request's `--ttl`, up to the daemon's `--max-ttl`), and the request is revoked after 3 wrong codes. After 5 wrong codes in total, exec is disabled until the daemon restarts.
- Clicking Approve in the dashboard is the approval too, for a request whose agent is waiting on it: it hands that agent the code. It's only in the dashboard, not in notifications. Approve and Deny only take clicks once they've stayed in place for a second, so a request timed to appear (or move) under your cursor doesn't get a click meant for something else. Without a dashboard (no terminal), `request --wait` is refused.
- The command that runs is the one stored at request time; exec only sends the id and code.
- A script request stores the script's content. On exec, the daemon writes it to a file with no name (`O_TMPFILE`, mode `0400`) and runs the interpreter of its `#!` line, split like the kernel does, with `/dev/fd/3` (that file) as the script: nothing else can open the file to change it. The script gets `/dev/fd/3` as `$0`, and no arguments.
- Commands run without a shell, with the daemon's environment (nothing from the agent), stdin from `/dev/null`, in their own session and process group, without a controlling terminal (so prompts that open `/dev/tty` fail instead of reaching the daemon's terminal). There is no time limit; the group is killed if the client disconnects or stops reading output for a minute.
- Only connections from your own uid are accepted. The socket is `0600` in a `0700` directory.
- Everything the agent controls is escaped before it reaches your terminal, so it can't hide text with terminal escapes or bidi characters.
- Notifications show the reason, command and request id, but not the code: anything with session bus access can read them. `--notify-code` adds the code to the body and the button label (`Copy 1234`). The **Copy code** button copies the code with `wl-copy --sensitive` (on stdin, not argv), which asks clipboard managers to keep it out of their history; clicking it counts as approving, since anything that can read your clipboard can use the code. The notification is closed, and a late click copies nothing, once the request is run, cancelled, expired or revoked.
- Warnings flag inline scripts, obfuscation, and files the agent might change between approval and execution (scripts, Makefiles, `package.json`, ...). They're hints: read the command.

Exit codes of `elevator exec`: the command's own, `125` for elevator errors.
