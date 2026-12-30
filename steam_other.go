//go:build !windows

package main

import "os"

func findSteam() string { return "" }

func openShared(path string) (*os.File, error) { return os.Open(path) }
