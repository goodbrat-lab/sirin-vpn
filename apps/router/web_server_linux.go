//go:build linux

package main

import (
	"os"
	"os/exec"
	"syscall"
)

func signalSelfHUP() {
	_ = syscall.Kill(os.Getpid(), syscall.SIGHUP)
}

func spawnDetachedServiceAction(action string) error {
	cmd := exec.Command("/etc/init.d/sirin", action)
	cmd.Stdin = nil
	cmd.Stdout = nil
	cmd.Stderr = nil
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setsid: true,
	}
	return cmd.Start()
}
