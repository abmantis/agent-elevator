package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/abmantis/agent-elevator/internal/client"
	"github.com/abmantis/agent-elevator/internal/daemon"
	"github.com/abmantis/agent-elevator/internal/proto"
)

// notifySendPath and wlCopyPath are set at build time via -ldflags; they fall
// back to PATH lookup.
var (
	notifySendPath = "notify-send"
	wlCopyPath     = "wl-copy"
)

const usage = `Agent Elevator: run commands outside the sandbox, approved by the user with a
one-time code or in the Agent Elevator dashboard.

usage:
  elevator request [--wait] [--ttl DURATION] [--reason TEXT] [--cwd DIR] -- COMMAND [ARGS...]
      Submit a command for approval and print its request id. Then ask the user
      for the 4-digit code shown in the Agent Elevator terminal.
      With --wait, wait for the user to approve it in the Agent Elevator
      dashboard instead, then print the exec command, with the code, to run it.
      The request expires after 15m, or after --ttl (e.g. 2h, up to the
      daemon's --max-ttl), if it hasn't been run by then.

  elevator exec ID CODE
      Run an approved command, streaming its output. Exits with the command's
      exit code (125: elevator error).

  elevator cancel ID
      Cancel a pending request you no longer need.

  elevator daemon [--no-notify] [--notify-code] [--max-ttl DURATION]
      Run the approval daemon, outside the sandbox, in a terminal agents can't see.
      --max-ttl is the longest --ttl a request may ask for (default 24h).

Commands run as your user, outside the sandbox, without a shell, with the
daemon's environment.
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}

	switch os.Args[1] {
	case "daemon":
		exitOnError(runDaemon(os.Args[2:]))
	case "request":
		exitOnError(runRequest(os.Args[2:]))
	case "exec":
		runExec(os.Args[2:])
	case "cancel":
		exitOnError(runCancel(os.Args[2:]))
	case "-h", "--help", "help":
		fmt.Print(usage)
	default:
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
}

func exitOnError(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, "elevator:", err)
		os.Exit(1)
	}
}

func runDaemon(args []string) error {
	cfg := daemon.DefaultConfig()
	fs := flag.NewFlagSet("daemon", flag.ExitOnError)
	noNotify := fs.Bool("no-notify", false, "don't send desktop notifications")
	fs.BoolVar(&cfg.NotifyCode, "notify-code", false, "include the code in notifications (only if agents can't read them)")
	fs.DurationVar(&cfg.MaxCodeTTL, "max-ttl", cfg.MaxCodeTTL, "longest --ttl a request may ask for")
	fs.Parse(args)
	if fs.NArg() > 0 {
		return fmt.Errorf("daemon: unexpected argument %q", fs.Arg(0))
	}
	cfg.Notify = !*noNotify
	cfg.NotifySendPath = notifySendPath
	cfg.WlCopyPath = wlCopyPath
	cfg.SocketPath = proto.SocketPath()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return daemon.ListenAndServe(ctx, cfg)
}

func runRequest(args []string) error {
	fs := flag.NewFlagSet("request", flag.ExitOnError)
	reason := fs.String("reason", "", "why the command is needed (shown to the user)")
	cwd := fs.String("cwd", "", "working directory outside the sandbox (default: current directory)")
	wait := fs.Bool("wait", false, "wait for the user to approve in the dashboard, then print the code")
	ttl := fs.Duration("ttl", 0, "how long the request stays valid, e.g. 2h (default: the daemon's, 15m)")
	fs.Parse(args)
	argv := fs.Args()
	if len(argv) == 0 {
		return errors.New("request: missing command; usage: elevator request [--reason TEXT] -- COMMAND [ARGS...]")
	}
	if *ttl < 0 {
		return errors.New("request: --ttl must be positive")
	}

	dir := *cwd
	if dir == "" {
		wd, err := os.Getwd()
		if err != nil {
			return err
		}
		dir = wd
	}
	dir, err := filepath.Abs(dir)
	if err != nil {
		return err
	}

	if *wait {
		var id string
		code, err := client.RequestWait(argv, dir, *reason, *ttl, func(i string) {
			id = i
			fmt.Printf("Request %s submitted, waiting for the user to approve it.\nIf this gets interrupted, ask the user for the 4-digit code shown in the Agent Elevator terminal, then run:\n  elevator exec %s <code>\n", id, id)
		})
		if err != nil {
			return err
		}
		fmt.Printf("Approved. Run:\n  elevator exec %s %s\n", id, code)
		return nil
	}

	id, err := client.Request(argv, dir, *reason, *ttl)
	if err != nil {
		return err
	}
	fmt.Printf("Request %s submitted.\nAsk the user for the 4-digit code shown in the Agent Elevator terminal, then run:\n  elevator exec %s <code>\nIf you no longer need it, run:\n  elevator cancel %s\n", id, id, id)
	return nil
}

func runCancel(args []string) error {
	if len(args) != 1 {
		fmt.Fprintln(os.Stderr, "usage: elevator cancel ID")
		os.Exit(2)
	}
	if err := client.Cancel(args[0]); err != nil {
		return err
	}
	fmt.Printf("Request %s cancelled.\n", args[0])
	return nil
}

func runExec(args []string) {
	if len(args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: elevator exec ID CODE")
		os.Exit(2)
	}
	code, err := client.Exec(args[0], args[1], os.Stdout, os.Stderr)
	if err != nil {
		fmt.Fprintln(os.Stderr, "elevator:", err)
		os.Exit(125)
	}
	os.Exit(code)
}
