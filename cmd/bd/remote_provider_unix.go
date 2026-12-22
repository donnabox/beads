//go:build darwin || linux

package main

import (
	"context"
	"net"
	"os"
	"os/exec"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// One private full-duplex socket per invocation. Neither profile inherits
// the terminal, diagnostics, caller credentials or a workspace environment.
func (launch verifiedProviderLaunch) startProvider(ctx context.Context) (net.Conn, func(), error) {
	pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	if err != nil {
		return nil, nil, errProvider
	}
	unix.CloseOnExec(pair[0])
	unix.CloseOnExec(pair[1])
	parent, child := os.NewFile(uintptr(pair[0]), "authn-client"), os.NewFile(uintptr(pair[1]), "authn-provider")
	defer parent.Close()
	defer child.Close()
	conn, err := net.FileConn(parent)
	if err != nil {
		return nil, nil, errProvider
	}
	cmd := exec.CommandContext(ctx, launch.executable, launch.args...)
	// Preserve interpreter environment discovery without reopening the source executable.
	cmd.Args[0] = launch.argv0
	cmd.Dir = launch.dir
	cmd.Env = []string{"PATH=/usr/bin:/bin"}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if launch.pipe {
		cmd.Env = append(cmd.Env, "BDP_USP_FD=3")
		cmd.ExtraFiles = []*os.File{child}
	} else {
		cmd.Stdin = child
		cmd.Stdout = child
	}
	if err := cmd.Start(); err != nil {
		_ = conn.Close()
		return nil, nil, errProvider
	}
	_ = conn.SetDeadline(time.Now().Add(45 * time.Second))
	closeChild := func() {
		_ = conn.Close()
		_ = unix.Kill(-cmd.Process.Pid, unix.SIGKILL)
		_ = cmd.Wait()
	}
	return conn, closeChild, nil
}

func providerOwner(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && int64(stat.Uid) == int64(os.Geteuid())
}
