//go:build linux

package main

import (
	"fmt"
	"os/exec"
	"syscall"
)

func checkInstallFreeSpace(dir string, requiredBytes uint64) error {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return fmt.Errorf("statfs %s: %w", dir, err)
	}
	avail := st.Bavail * uint64(st.Bsize)
	if avail < requiredBytes {
		return fmt.Errorf("недостаточно места на %s: свободно %d байт, нужно %d байт", dir, avail, requiredBytes)
	}
	return nil
}

// launchRollbackWatchdog запускает отвязанный от текущей группы процессов shell-скрипт (Setsid),
// который через timeoutSec секунд проверяет наличие /etc/sirin/update-pending.json.
// Если новый бинарник не подтвердил подъём туннеля — автоматически откатывает .prev и перезапускает сервис.
func launchRollbackWatchdog(targetVer string, timeoutSec int) error {
	script := fmt.Sprintf(
		`sleep %d; if [ -f %q ]; then logger -t sirin-updater "OTA %s failed to confirm within %ds, rolling back"; mv -f %q %q && chmod +x %q; rm -f %q; printf '{"failed_version":"%s","last_error":"rollback: tunnel did not confirm in %ds"}\n' > %q; /etc/init.d/sirin restart; fi`,
		timeoutSec,
		routerPendingMarkerPath,
		targetVer,
		timeoutSec,
		routerPrevBinaryPath,
		routerBinaryPath,
		routerBinaryPath,
		routerPendingMarkerPath,
		targetVer,
		timeoutSec,
		routerUpdateStatePath,
	)
	cmd := exec.Command("/bin/sh", "-c", script)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	return cmd.Start()
}

func triggerServiceRestart() error {
	cmd := exec.Command("/bin/sh", "-c", "sleep 1; /etc/init.d/sirin restart")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	return cmd.Start()
}
