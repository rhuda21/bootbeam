//go:build !windows

package main

// The Windows administrator helper only exists on Windows. These stubs keep
// main() and the shutdown path buildable everywhere else.
func maybeRunElevationHelper(bool, string, int) bool { return false }
func stopElevationHelper()                           {}
