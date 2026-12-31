//go:build linux || darwin

package main

import "syscall"

// mayChange returns why this process may not add or remove files in dir, or
// nil when it may.
func mayChange(dir string) error {
	const writeAndSearch = 0x2 | 0x1 // W_OK and X_OK of access(2)
	return syscall.Access(dir, writeAndSearch)
}
