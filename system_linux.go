package main

import (
	"os"
	"syscall"

	sys "golang.org/x/sys/unix"
)

// blockSize is what a disk's space is counted in. That is not always the size
// that is best to read and write, which Bsize is on file systems in user space.
func blockSize(disk *syscall.Statfs_t) uint64 {
	if disk.Frsize > 0 {
		return uint64(disk.Frsize)
	}
	return uint64(disk.Bsize)
}

// forgetCached drops what memory holds of a part of a file, or, with a length
// of 0, of all that follows. It is read from the disk again then, and does not
// take the place of what others read.
func forgetCached(file *os.File, from, length int64) {
	sys.Fadvise(int(file.Fd()), from, length, sys.FADV_DONTNEED)
}

// lowerPriority has this thread wait for the disk and the processor until no
// other wants them. It is best effort: not every disk scheduler knows of it.
func lowerPriority() {
	const (
		thisThread = 1       // IOPRIO_WHO_PROCESS, which with 0 is the thread
		idle       = 3 << 13 // IOPRIO_CLASS_IDLE
	)
	sys.Syscall(sys.SYS_IOPRIO_SET, thisThread, 0, idle)
	sys.Setpriority(sys.PRIO_PROCESS, 0, 19)
}
