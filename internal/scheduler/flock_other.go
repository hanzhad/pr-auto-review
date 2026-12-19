//go:build !linux && !darwin

package scheduler

func flockTryEx(uintptr) error  { return nil }
func flockUnlock(uintptr) error { return nil }
