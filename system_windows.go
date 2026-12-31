package main

import (
	"io/fs"
	"os"

	"golang.org/x/sys/windows"
)

// mayChange cannot tell here what this process may do in a directory without
// trying.
func mayChange(string) error { return nil }

// diskSpace returns how much is free, to this user, on the disk that holds dir,
// and how large that is.
func diskSpace(dir string) (free, total uint64, err error) {
	name, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return 0, 0, err
	}
	err = windows.GetDiskFreeSpaceEx(name, &free, &total, nil)
	return free, total, err
}

// linksOf returns which file name is, of root, how many names the file has, and
// how much of the disk it takes.
func linksOf(root *os.Root, name string, _ fs.FileInfo) (id fileID, names, size uint64, err error) {
	file, err := root.Open(name)
	if err != nil {
		return fileID{}, 0, 0, err
	}
	defer file.Close()
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(windows.Handle(file.Fd()), &info); err != nil {
		return fileID{}, 0, 0, err
	}
	return fileID{uint64(info.VolumeSerialNumber), uint64(info.FileIndexHigh)<<32 | uint64(info.FileIndexLow)},
		uint64(info.NumberOfLinks), uint64(info.FileSizeHigh)<<32 | uint64(info.FileSizeLow), nil
}
