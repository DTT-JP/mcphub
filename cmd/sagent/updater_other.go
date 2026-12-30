//go:build !windows

package main

import "context"

func startPeriodicUpdateCheck(_ context.Context, _ string) {}
