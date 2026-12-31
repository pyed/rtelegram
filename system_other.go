//go:build !linux && !darwin && !windows

package main

import (
	"errors"
	"io/fs"
	"os"
)

// mayChange cannot tell here what this process may do in a directory without
// trying.
func mayChange(string) error { return nil }

// diskSpace cannot tell here how much is free.
func diskSpace(string) (free, total uint64, err error) { return 0, 0, errors.ErrUnsupported }

// linksOf cannot tell here how many names a file has.
func linksOf(*os.Root, string, fs.FileInfo) (id fileID, names, size uint64, err error) {
	return fileID{}, 0, 0, errors.ErrUnsupported
}
