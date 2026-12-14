package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/abmantis/agent-elevator/internal/client"
	"github.com/abmantis/agent-elevator/internal/daemon"
	"github.com/abmantis/agent-elevator/internal/proto"
)

// notifySendPath, wlCopyPath and notifyIcon are set at build time via
// -ldflags; they fall back to PATH lookup and the icon theme.
var (
	notifySendPath = "notify-send"
	wlCopyPath     = "wl-copy"
	notifyIcon     = "agent-elevator"
)

const usage = `Agent Elevator: run commands outside the sandbox, approved by the user with a
one-time code or in the Agent Elevator dashboard.

usage:
  elevator request [--wait] [--ttl DURATION] [--reason TEXT] [--cwd DIR] -- COMMAND [ARGS...]
      Submit a command for approval and print its request id. Then ask the user
      for the 4-digit code shown in the Agent Elevator terminal.
      With --wait, wait for the user to approve it in the Agent Elevator
      dashboard instead, then print the exec command, with the code, to run it.
      If the request is run with its code meanwhile, the wait ends successfully.
      The request expires after 15m, or after --ttl (e.g. 2h, up to the
      daemon's --max-ttl), if it hasn't been run by then.

  elevator request [--wait] [--ttl DURATION] [--reason TEXT] [--cwd DIR] --script FILE
      Like the above, for a script read from FILE (- for stdin) now. The daemon
      stores it and runs that copy, with the interpreter of its #! line (an
      absolute path), so changing FILE later changes nothing.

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
	cfg.NotifyIcon = notifyIcon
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
	scriptFile := fs.String("script", "", "run the script in this file (- for stdin) instead of a command")
	fs.Parse(args)
	argv := fs.Args()
	var script string
	if *scriptFile != "" {
		if len(argv) > 0 {
			return errors.New("request: --script takes no command")
		}
		var err error
		if script, err = readScript(*scriptFile); err != nil {
			return err
		}
	} else if len(argv) == 0 {
		return errors.New("request: missing command; usage: elevator request [--reason TEXT] -- COMMAND [ARGS...], or --script FILE")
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
		submitted := func(i string) {
			id = i
			fmt.Printf("Request %s submitted, waiting for the user to approve it.\nIf this gets interrupted, ask the user for the 4-digit code shown in the Agent Elevator terminal, then run:\n  elevator exec %s <code>\n", id, id)
		}
		var code string
		if script != "" {
			code, err = client.RequestScriptWait(script, dir, *reason, *ttl, submitted)
		} else {
			code, err = client.RequestWait(argv, dir, *reason, *ttl, submitted)
		}
		if errors.Is(err, client.ErrRun) {
			fmt.Printf("Request %s was run with its code by elevator exec.\n", id)
			return nil
		}
		if err != nil {
			return err
		}
		fmt.Printf("Approved. Run:\n  elevator exec %s %s\n", id, code)
		return nil
	}

	var id string
	if script != "" {
		id, err = client.RequestScript(script, dir, *reason, *ttl)
	} else {
		id, err = client.Request(argv, dir, *reason, *ttl)
	}
	if err != nil {
		return err
	}
	fmt.Printf("Request %s submitted.\nAsk the user for the 4-digit code shown in the Agent Elevator terminal, then run:\n  elevator exec %s <code>\nIf you no longer need it, run:\n  elevator cancel %s\n", id, id, id)
	return nil
}

// readScript reads the script in file, or stdin for "-".
func readScript(file string) (string, error) {
	f := os.Stdin
	if file != "-" {
		var err error
		if f, err = os.Open(file); err != nil {
			return "", fmt.Errorf("request: %w", err)
		}
		defer f.Close()
	}
	b, err := io.ReadAll(io.LimitReader(f, proto.MaxScriptSize+1))
	if err != nil {
		return "", fmt.Errorf("request: reading the script: %w", err)
	}
	if len(b) > proto.MaxScriptSize {
		return "", fmt.Errorf("request: the script is larger than %d KiB", proto.MaxScriptSize>>10)
	}
	if len(b) == 0 {
		return "", errors.New("request: the script is empty")
	}
	return string(b), nil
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
