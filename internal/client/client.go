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

func roundTrip(req proto.Request) (proto.RequestResponse, error) {
	conn, err := dial(req)
	if err != nil {
		return proto.RequestResponse{}, err
	}
	defer conn.Close()

	var resp proto.RequestResponse
	if err := json.NewDecoder(conn).Decode(&resp); err != nil {
		return resp, fmt.Errorf("reading response: %w", err)
	}
	if !resp.OK {
		return resp, errors.New(resp.Error)
	}
	return resp, nil
}

// Request submits argv for approval and returns the request id.
func Request(argv []string, cwd, reason string) (string, error) {
	resp, err := roundTrip(proto.Request{Op: proto.OpRequest, Argv: argv, Cwd: cwd, Reason: reason})
	return resp.ID, err
}

// RequestWait submits argv for approval, calls submitted with the request id,
// and waits for the user to approve it in the daemon's dashboard. Then it runs
// like Exec. If the request is dropped instead (denied, expired, cancelled),
// the error says why.
func RequestWait(argv []string, cwd, reason string, submitted func(id string), stdout, stderr io.Writer) (int, error) {
	conn, err := dial(proto.Request{Op: proto.OpRequest, Argv: argv, Cwd: cwd, Reason: reason, Wait: true})
	if err != nil {
		return 0, err
	}
	defer conn.Close()

	dec := json.NewDecoder(conn)
	var resp proto.RequestResponse
	if err := dec.Decode(&resp); err != nil {
		return 0, fmt.Errorf("reading response: %w", err)
	}
	if !resp.OK {
		return 0, errors.New(resp.Error)
	}
	submitted(resp.ID)
	return stream(dec, stdout, stderr)
}

// Cancel drops a pending request.
func Cancel(id string) error {
	_, err := roundTrip(proto.Request{Op: proto.OpCancel, ID: id})
	return err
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
	return stream(json.NewDecoder(conn), stdout, stderr)
}

// stream copies a command's output frames to stdout and stderr and returns its
// exit code.
func stream(dec *json.Decoder, stdout, stderr io.Writer) (int, error) {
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
