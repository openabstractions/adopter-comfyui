//go:build !windows

package main

// readRegisteredPrograms has no uninstall registry to read off Windows.
func readRegisteredPrograms() ([]registeredProgram, error) { return nil, nil }
