//go:build !windows

package main

// Non-Windows builds (tests / headless) use the virtual desktop only.
func newSNPDesktop(_ *Agent) snpDesktop { return newHeadlessDesktop() }
