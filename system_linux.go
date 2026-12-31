package main

import "syscall"

// blockSize is what a disk's space is counted in. That is not always the size
// that is best to read and write, which Bsize is on file systems in user space.
func blockSize(disk *syscall.Statfs_t) uint64 {
	if disk.Frsize > 0 {
		return uint64(disk.Frsize)
	}
	return uint64(disk.Bsize)
}
