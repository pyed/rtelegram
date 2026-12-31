package main

import "syscall"

// blockSize is what a disk's space is counted in.
func blockSize(disk *syscall.Statfs_t) uint64 { return uint64(disk.Bsize) }
