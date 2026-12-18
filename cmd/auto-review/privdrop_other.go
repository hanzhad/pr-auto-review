//go:build !linux

package main

func insideContainer() bool { return false }

func dropContainerPrivileges() error {
	return nil
}
