package hostproxy

import (
	"os"
	"runtime"
	"testing"
)

func newFakeDetector(goos string, markers map[string]bool, files map[string]string) Detector {
	return Detector{
		GOOS: goos,
		Stat: func(path string) (os.FileInfo, error) {
			if markers[path] {
				return nil, nil
			}
			return nil, os.ErrNotExist
		},
		ReadFile: func(path string) ([]byte, error) {
			if data, ok := files[path]; ok {
				return []byte(data), nil
			}
			return nil, os.ErrNotExist
		},
	}
}

func TestDetectorNonLinuxAlwaysFalse(t *testing.T) {
	markers := map[string]bool{
		"/.dockerenv":        true,
		"/run/.containerenv": true,
	}
	files := map[string]string{
		"/proc/1/cgroup":    "0::/docker/abcdef123456\n",
		"/proc/self/cgroup": "0::/containerd/abcdef123456\n",
	}
	for _, goos := range []string{"darwin", "windows", "freebsd"} {
		d := newFakeDetector(goos, markers, files)
		if d.InsideContainer() {
			t.Fatalf("GOOS=%q: expected false even with container markers and cgroups", goos)
		}
	}
}

func TestDetectorMarkerFiles(t *testing.T) {
	cases := []struct {
		name   string
		marker string
	}{
		{name: "dockerenv", marker: "/.dockerenv"},
		{name: "containerenv", marker: "/run/.containerenv"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := newFakeDetector("linux", map[string]bool{tc.marker: true}, nil)
			if !d.InsideContainer() {
				t.Fatalf("expected true when %s exists on linux", tc.marker)
			}
		})
	}
}

func TestDetectorCgroupTokens(t *testing.T) {
	tokens := []string{
		"/docker/",
		"/docker-",
		"/kubepods",
		"/containerd",
		"/libpod",
		"/lxc/",
		"/podman",
		"/crio",
	}
	for _, tok := range tokens {
		for _, procPath := range []string{"/proc/1/cgroup", "/proc/self/cgroup"} {
			t.Run(procPath+"_"+tok, func(t *testing.T) {
				files := map[string]string{
					procPath: "0::/system.slice" + tok + "0123456789abcdef\n",
				}
				d := newFakeDetector("linux", nil, files)
				if !d.InsideContainer() {
					t.Fatalf("expected true for %s containing %q", procPath, tok)
				}
			})
		}
	}

	// Case-insensitive match check.
	d := newFakeDetector("linux", nil, map[string]string{
		"/proc/1/cgroup": "0::/DOCKER/0123456789abcdef\n",
	})
	if !d.InsideContainer() {
		t.Fatalf("expected case-insensitive cgroup match for /DOCKER/")
	}
}

func TestDetectorCleanLinuxAndWSL2HostFalse(t *testing.T) {
	cases := []struct {
		name  string
		files map[string]string
	}{
		{
			name: "wsl2 cgroup v2 root",
			files: map[string]string{
				"/proc/1/cgroup":    "0::/\n",
				"/proc/self/cgroup": "0::/\n",
			},
		},
		{
			name: "bare linux systemd user slice",
			files: map[string]string{
				"/proc/1/cgroup":    "0::/init.scope\n",
				"/proc/self/cgroup": "0::/user.slice/user-1000.slice/session-1.scope\n",
			},
		},
		{
			name:  "no proc files",
			files: nil,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := newFakeDetector("linux", nil, tc.files)
			if d.InsideContainer() {
				t.Fatalf("expected false for clean host case %q", tc.name)
			}
		})
	}
}

func TestInsideContainerIgnoresEnvOverrides(t *testing.T) {
	before := InsideContainer()
	if runtime.GOOS != "linux" && before {
		t.Fatalf("expected InsideContainer() == false on non-linux %s", runtime.GOOS)
	}

	t.Setenv(LocalEnvVar, "1")
	t.Setenv(ContainerEnvVar, "custom-container")
	t.Setenv("CONTAINER", "docker")
	t.Setenv("DOCKER_CONTAINER", "true")
	afterTrue := InsideContainer()

	t.Setenv(LocalEnvVar, "0")
	t.Setenv(ContainerEnvVar, "")
	t.Setenv("CONTAINER", "")
	t.Setenv("DOCKER_CONTAINER", "")
	afterFalse := InsideContainer()

	if afterTrue != before || afterFalse != before {
		t.Fatalf("env vars changed InsideContainer(): before=%v afterTrue=%v afterFalse=%v", before, afterTrue, afterFalse)
	}
}
