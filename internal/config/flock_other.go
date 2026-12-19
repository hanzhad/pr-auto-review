//go:build !linux && !darwin

package config

func flockExclusive(uintptr) error { return nil }
func flockUnlock(uintptr) error    { return nil }
