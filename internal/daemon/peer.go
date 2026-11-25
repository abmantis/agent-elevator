package daemon

import (
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"syscall"
)

// peer describes the process on the other end of a connection. Everything
// except UID and PID is informational: the sandboxed process controls it.
type peer struct {
	UID int
	PID int
	// Cwd is the requester's working directory as seen from outside the sandbox.
	Cwd string
	// Chain holds process names from the requester up its ancestors.
	Chain []string
	// Sandbox names the firejail sandbox the requester runs in, if any.
	Sandbox string
}

const maxChain = 8

func peerInfo(conn *net.UnixConn) (peer, error) {
	raw, err := conn.SyscallConn()
	if err != nil {
		return peer{}, err
	}
	var cred *syscall.Ucred
	var credErr error
	if err := raw.Control(func(fd uintptr) {
		cred, credErr = syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
	}); err != nil {
		return peer{}, err
	}
	if credErr != nil {
		return peer{}, credErr
	}

	// SO_PEERCRED reports the pid in our pid namespace, even if the peer is
	// in firejail's, so /proc lookups below see the real process.
	p := peer{UID: int(cred.Uid), PID: int(cred.Pid)}
	p.Cwd, _ = os.Readlink(fmt.Sprintf("/proc/%d/cwd", p.PID))
	for pid := p.PID; pid > 1 && len(p.Chain) < maxChain; {
		name, ppid, err := procStatus(pid)
		if err != nil {
			break
		}
		p.Chain = append(p.Chain, name)
		if name == "firejail" {
			p.Sandbox = firejailName(pid)
			break
		}
		pid = ppid
	}
	return p, nil
}

func (p peer) String() string {
	s := fmt.Sprintf("pid %d", p.PID)
	if len(p.Chain) > 0 {
		s += " " + strings.Join(p.Chain, " ← ")
	}
	if p.Sandbox != "" {
		s += " [" + p.Sandbox + "]"
	} else {
		s += " [not in firejail]"
	}
	return s
}

func procStatus(pid int) (name string, ppid int, err error) {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		return "", 0, err
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		if v, ok := strings.CutPrefix(line, "Name:"); ok {
			name = strings.TrimSpace(v)
		} else if v, ok := strings.CutPrefix(line, "PPid:"); ok {
			ppid, _ = strconv.Atoi(strings.TrimSpace(v))
		}
	}
	return name, ppid, nil
}

func firejailName(pid int) string {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
	if err == nil {
		for arg := range strings.SplitSeq(string(data), "\x00") {
			if v, ok := strings.CutPrefix(arg, "--name="); ok {
				return "firejail: " + v
			}
		}
	}
	return "firejail"
}
