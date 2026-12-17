//go:build !linux

package main

import "os/exec"

func signalSelfHUP() {}

func spawnDetachedServiceAction(action string) error {
	cmd := exec.Command("/etc/init.d/sirin", action)
	return cmd.Start()
}
