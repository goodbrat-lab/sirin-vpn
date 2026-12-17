//go:build linux

package main

import (
	"syscall"
)

const wanBypassMark = 0x2

func markWanSocket(network, address string, c syscall.RawConn) error {
	var sockErr error
	err := c.Control(func(fd uintptr) {
		sockErr = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_MARK, wanBypassMark)
	})
	if err != nil {
		return err
	}
	return sockErr
}
