//go:build !linux

package main

import "syscall"

func markWanSocket(network, address string, c syscall.RawConn) error {
	return nil
}
