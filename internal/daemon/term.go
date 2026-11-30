package daemon

import (
	"os"
	"runtime"
	"slices"
	"syscall"
	"unsafe"
)

func ioctl(f *os.File, req uintptr, arg unsafe.Pointer) error {
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), req, uintptr(arg)); errno != 0 {
		return errno
	}
	return nil
}

func getTermios(f *os.File) (*syscall.Termios, error) {
	var t syscall.Termios
	if err := ioctl(f, syscall.TCGETS, unsafe.Pointer(&t)); err != nil {
		return nil, err
	}
	return &t, nil
}

// setTermios sets f's mode; with flush it first drops unread input, where
// we know the request for that (syscall lacks TCSETSF).
func setTermios(f *os.File, t *syscall.Termios, flush bool) error {
	req := uintptr(syscall.TCSETS)
	if flush && slices.Contains([]string{"386", "amd64", "arm", "arm64", "loong64", "riscv64"}, runtime.GOARCH) {
		req = 0x5404 // TCSETSF
	}
	return ioctl(f, req, unsafe.Pointer(t))
}

// isForegroundTerminal reports whether f is a terminal whose foreground
// process group is ours, so reading it or changing its mode won't stop us.
func isForegroundTerminal(f *os.File) bool {
	if _, err := getTermios(f); err != nil {
		return false
	}
	var pgrp int32
	if err := ioctl(f, syscall.TIOCGPGRP, unsafe.Pointer(&pgrp)); err != nil {
		return false
	}
	return int(pgrp) == syscall.Getpgrp()
}

func termSize(f *os.File) (width, height int, err error) {
	var ws struct{ Row, Col, X, Y uint16 }
	if err := ioctl(f, syscall.TIOCGWINSZ, unsafe.Pointer(&ws)); err != nil {
		return 0, 0, err
	}
	return int(ws.Col), int(ws.Row), nil
}
