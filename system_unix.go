//go:build linux || darwin

package main

import (
	"errors"
	"io/fs"
	"os"
	"syscall"
)

// mayChange returns why this process may not add or remove files in dir, or
// nil when it may.
func mayChange(dir string) error {
	const writeAndSearch = 0x2 | 0x1 // W_OK and X_OK of access(2)
	return syscall.Access(dir, writeAndSearch)
}

// diskSpace returns how much is free, to users other than root, on the disk
// that holds dir, and how large that is.
func diskSpace(dir string) (free, total uint64, err error) {
	var disk syscall.Statfs_t
	if err := syscall.Statfs(dir, &disk); err != nil {
		return 0, 0, err
	}
	block := blockSize(&disk)
	return disk.Bavail * block, disk.Blocks * block, nil
}

// linksOf returns which file name is, of root, how many names the file has, and
// how much of the disk it takes. info is what root.Lstat says of it.
func linksOf(_ *os.Root, _ string, info fs.FileInfo) (id fileID, names, size uint64, err error) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fileID{}, 0, 0, errors.ErrUnsupported
	}
	const block = 512 // whatever the file system's own
	return fileID{uint64(stat.Dev), uint64(stat.Ino)}, uint64(stat.Nlink), uint64(stat.Blocks) * block, nil
}
