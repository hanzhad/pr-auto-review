//go:build !linux

package secret

func IsTmpfs(string) bool { return false }
