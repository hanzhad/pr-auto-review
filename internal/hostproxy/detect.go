package hostproxy

import (
	"os"
	"runtime"
	"strings"
)

var (
	containerMarkerPaths = []string{"/.dockerenv", "/run/.containerenv"}
	containerCgroupPaths = []string{"/proc/1/cgroup", "/proc/self/cgroup"}
	containerCgroupHints = []string{
		"/docker/",
		"/docker-",
		"/kubepods",
		"/containerd",
		"/libpod",
		"/lxc/",
		"/podman",
		"/crio",
	}
)

// Detector checks whether the current process runs inside a container.
// Zero-value fields default to runtime.GOOS, os.Stat, and os.ReadFile.
type Detector struct {
	GOOS     string
	Stat     func(string) (os.FileInfo, error)
	ReadFile func(string) ([]byte, error)
}

// InsideContainer reports whether the detected runtime is inside a container.
// No environment variable may override this result.
func (d Detector) InsideContainer() bool {
	goos := d.GOOS
	if goos == "" {
		goos = runtime.GOOS
	}
	if goos != "linux" {
		return false
	}
	statFn := d.Stat
	if statFn == nil {
		statFn = os.Stat
	}
	for _, p := range containerMarkerPaths {
		if _, err := statFn(p); err == nil {
			return true
		}
	}
	readFn := d.ReadFile
	if readFn == nil {
		readFn = os.ReadFile
	}
	for _, p := range containerCgroupPaths {
		raw, err := readFn(p)
		if err != nil {
			continue
		}
		lower := strings.ToLower(string(raw))
		for _, tok := range containerCgroupHints {
			if strings.Contains(lower, tok) {
				return true
			}
		}
	}
	return false
}

// InsideContainer reports whether the current process runs inside a container.
// No environment variable may override this result.
func InsideContainer() bool {
	return platformInsideContainer()
}
