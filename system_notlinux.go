//go:build !linux

package main

import "os"

// forgetCached cannot have this system read a file from the disk again.
func forgetCached(*os.File, int64, int64) {}

// lowerPriority has no lower priority to give here.
func lowerPriority() {}
