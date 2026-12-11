//go:build !linux

package main

import "errors"

func checkInstallFreeSpace(dir string, requiredBytes uint64) error {
	return nil
}

func launchRollbackWatchdog(targetVer string, timeoutSec int) error {
	return errors.New("OTA rollback watchdog поддерживается только на Linux/OpenWrt")
}

func triggerServiceRestart() error {
	return errors.New("service restart поддерживается только на Linux/OpenWrt")
}
