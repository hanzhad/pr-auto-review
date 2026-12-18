//go:build !linux

package main

func dropContainerPrivileges() error {
	return nil
}
