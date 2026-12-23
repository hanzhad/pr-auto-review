//go:build linux

package hostproxy

func platformInsideContainer() bool {
	return (Detector{}).InsideContainer()
}
