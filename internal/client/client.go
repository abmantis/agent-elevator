// Package client talks to the elevator daemon from inside the sandbox.
package client

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"time"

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

// ttlSeconds converts ttl to whole seconds for the wire, rounding up so that
// any positive ttl stays positive. 0 means the daemon's default.
func ttlSeconds(ttl time.Duration) int64 {
	return int64((ttl + time.Second - 1) / time.Second)
}

// Request submits argv for approval and returns the request id. The request
// stays redeemable for ttl, or the daemon's default if ttl is 0.
func Request(argv []string, cwd, reason string, ttl time.Duration) (string, error) {
	return submit(proto.Request{Argv: argv, Cwd: cwd, Reason: reason, TTL: ttlSeconds(ttl)})
}

// RequestScript is Request for a script, which the daemon stores and runs
// with the interpreter of its "#!" line.
func RequestScript(script, cwd, reason string, ttl time.Duration) (string, error) {
	return submit(proto.Request{Script: script, Cwd: cwd, Reason: reason, TTL: ttlSeconds(ttl)})
}

// ErrRun is returned by RequestWait when the request was run with its code by
// Exec instead of approved. Running it is not a failure.
var ErrRun = errors.New("request run with its code by elevator exec")

// RequestWait submits argv for approval, calls submitted with the request id,
// and waits for the user to approve it in the daemon's dashboard. It returns
// the code to run it with Exec, or ErrRun if it was run with its code. If the
// request is dropped instead (denied, expired, cancelled), the error says why.
// ttl is as for Request.
func RequestWait(argv []string, cwd, reason string, ttl time.Duration, submitted func(id string)) (string, error) {
	return submitWait(proto.Request{Argv: argv, Cwd: cwd, Reason: reason, TTL: ttlSeconds(ttl)}, submitted)
}

// RequestScriptWait is RequestWait for a script, as RequestScript.
func RequestScriptWait(script, cwd, reason string, ttl time.Duration, submitted func(id string)) (string, error) {
	return submitWait(proto.Request{Script: script, Cwd: cwd, Reason: reason, TTL: ttlSeconds(ttl)}, submitted)
}

func submit(req proto.Request) (string, error) {
	req.Op = proto.OpRequest
	resp, err := roundTrip(req)
	return resp.ID, err
}

func submitWait(req proto.Request, submitted func(id string)) (string, error) {
	req.Op, req.Wait = proto.OpRequest, true
	conn, err := dial(req)
	if err != nil {
		return "", err
	}
	defer conn.Close()

	dec := json.NewDecoder(conn)
	var resp proto.RequestResponse
	if err := dec.Decode(&resp); err != nil {
		return "", fmt.Errorf("reading response: %w", err)
	}
	if !resp.OK {
		return "", errors.New(resp.Error)
	}
	submitted(resp.ID)

	resp = proto.RequestResponse{}
	if err := dec.Decode(&resp); err != nil {
		return "", fmt.Errorf("connection to the daemon lost: %w", err)
	}
	if !resp.OK {
		return "", errors.New(resp.Error)
	}
	if resp.Ran {
		return "", ErrRun
	}
	return resp.Code, nil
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
