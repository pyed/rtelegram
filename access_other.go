//go:build !linux && !darwin

package main

// mayChange cannot tell here what this process may do in a directory without
// trying.
func mayChange(string) error { return nil }
