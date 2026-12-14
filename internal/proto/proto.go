// Package proto defines the wire protocol between the elevator client and daemon:
// newline-delimited JSON over a unix stream socket, one connection per operation.
package proto

import (
	"fmt"
	"os"
	"path/filepath"
)

const (
	OpRequest = "request"
	OpExec    = "exec"
	OpCancel  = "cancel"

	FrameStdout = "out"
	FrameStderr = "err"
	FrameExit   = "exit"
	FrameError  = "error"

	// MaxRequestSize bounds a single client request.
	MaxRequestSize = 1 << 20
	// MaxScriptSize bounds a script, so its request fits in MaxRequestSize.
	MaxScriptSize = 512 << 10
)

// Request is the single message a client sends on a connection.
type Request struct {
	Op     string   `json:"op"`
	Argv   []string `json:"argv,omitempty"`
	Cwd    string   `json:"cwd,omitempty"`
	Reason string   `json:"reason,omitempty"`
	ID     string   `json:"id,omitempty"`
	Code   string   `json:"code,omitempty"`
	// Script is run in place of Argv: the daemon runs the interpreter of its
	// "#!" line on the script it stores, not on a file the agent can change.
	Script string `json:"script,omitempty"`
	// Wait keeps an OpRequest connection open after the RequestResponse until
	// the user approves the request in the dashboard. A second RequestResponse
	// then carries the code for OpExec, says the request was run with its code
	// (Ran), or says why the request was dropped.
	Wait bool `json:"wait,omitempty"`
	// TTL is how long, in seconds, an OpRequest stays redeemable. 0 means the
	// daemon's default.
	TTL int64 `json:"ttl,omitempty"`
}

// RequestResponse answers an OpRequest or OpCancel.
type RequestResponse struct {
	OK    bool   `json:"ok"`
	ID    string `json:"id,omitempty"`
	Code  string `json:"code,omitempty"`
	Error string `json:"error,omitempty"`
	// Ran answers a waiting OpRequest whose request was run with its code by
	// OpExec instead of approved.
	Ran bool `json:"ran,omitempty"`
}

// Frame is one message of the stream answering an OpExec.
// The stream ends with a FrameExit or FrameError frame.
type Frame struct {
	T     string `json:"t"`
	D     []byte `json:"d,omitempty"`
	Code  int    `json:"code,omitempty"`
	Error string `json:"error,omitempty"`
}

// SocketPath returns the daemon socket path: $AGENT_ELEVATOR_SOCKET, or
// $XDG_RUNTIME_DIR/agent-elevator/sock.
func SocketPath() string {
	if p := os.Getenv("AGENT_ELEVATOR_SOCKET"); p != "" {
		return p
	}
	dir := os.Getenv("XDG_RUNTIME_DIR")
	if dir == "" {
		dir = fmt.Sprintf("/run/user/%d", os.Getuid())
	}
	return filepath.Join(dir, "agent-elevator", "sock")
}
