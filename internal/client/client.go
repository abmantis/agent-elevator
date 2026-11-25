// Package client talks to the elevator daemon from inside the sandbox.
package client

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"

	"github.com/abmantis/agent-elevator/internal/proto"
)

func dial(req proto.Request) (net.Conn, error) {
	path := proto.SocketPath()
	conn, err := net.Dial("unix", path)
	if err != nil {
		return nil, fmt.Errorf("cannot connect to the daemon at %s: %w (is `elevator daemon` running outside the sandbox?)", path, err)
	}
	if err := json.NewEncoder(conn).Encode(req); err != nil {
		conn.Close()
		return nil, fmt.Errorf("sending request: %w", err)
	}
	return conn, nil
}

// Request submits argv for approval and returns the request id.
func Request(argv []string, cwd, reason string) (string, error) {
	conn, err := dial(proto.Request{Op: proto.OpRequest, Argv: argv, Cwd: cwd, Reason: reason})
	if err != nil {
		return "", err
	}
	defer conn.Close()

	var resp proto.RequestResponse
	if err := json.NewDecoder(conn).Decode(&resp); err != nil {
		return "", fmt.Errorf("reading response: %w", err)
	}
	if !resp.OK {
		return "", errors.New(resp.Error)
	}
	return resp.ID, nil
}

// Exec redeems an approved request, streams the command's output to stdout and
// stderr, and returns its exit code. A non-nil error means the command didn't
// run to completion for reasons other than its own exit status.
func Exec(id, code string, stdout, stderr io.Writer) (int, error) {
	// Never half-close the connection: the daemon treats EOF as the client
	// going away and kills the command.
	conn, err := dial(proto.Request{Op: proto.OpExec, ID: id, Code: code})
	if err != nil {
		return 0, err
	}
	defer conn.Close()

	dec := json.NewDecoder(conn)
	for {
		var f proto.Frame
		if err := dec.Decode(&f); err != nil {
			return 0, fmt.Errorf("connection to the daemon lost: %w", err)
		}
		switch f.T {
		case proto.FrameStdout:
			stdout.Write(f.D)
		case proto.FrameStderr:
			stderr.Write(f.D)
		case proto.FrameExit:
			if f.Error != "" {
				fmt.Fprintln(stderr, "elevator:", f.Error)
			}
			return f.Code, nil
		case proto.FrameError:
			return 0, errors.New(f.Error)
		}
	}
}
