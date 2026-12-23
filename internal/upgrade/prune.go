package upgrade

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
)

const runtimeDirDest = "/run/auto-review"

// PruneSupersededImages removes outdated image tags and dangling images
// belonging to imageRepo or auto-review:local, leaving activeImageID untouched.
func PruneSupersededImages(ctx context.Context, runner DockerRunner, imageRepo, activeImageID string) (pruned []string, warnings []string) {
	activeImageID = strings.TrimSpace(activeImageID)
	if activeImageID == "" {
		return nil, nil
	}
	imageRepo = cmp.Or(strings.TrimSpace(imageRepo), defaultImageRepo)
	out, err := runner.Run(ctx, DockerCmd{Args: []string{"images", "--no-trunc", "--format", "{{.Repository}}:{{.Tag}}\t{{.ID}}"}})
	if err != nil {
		return nil, []string{fmt.Sprintf("list docker images failed: %s", cmp.Or(scrubStderr(out.Stderr), err.Error()))}
	}
	seen := make(map[string]struct{})
	var targets []string
	for _, line := range strings.Split(string(out.Stdout), "\n") {
		repoTag, id, ok := strings.Cut(strings.TrimSpace(line), "\t")
		if !ok {
			continue
		}
		repoTag = strings.TrimSpace(repoTag)
		id = strings.TrimSpace(id)
		if id == "" || id == activeImageID {
			continue
		}
		sep := strings.LastIndex(repoTag, ":")
		if sep <= 0 || sep >= len(repoTag)-1 {
			continue
		}
		repo, tag := repoTag[:sep], repoTag[sep+1:]
		if repo != imageRepo && repoTag != "auto-review:local" && !(repo == "auto-review" && tag == "<none>") {
			continue
		}
		target := repoTag
		if tag == "<none>" {
			target = id
		}
		if _, dup := seen[target]; dup {
			continue
		}
		seen[target] = struct{}{}
		targets = append(targets, target)
	}
	slices.Sort(targets)
	for _, target := range targets {
		rmOut, rmErr := runner.Run(ctx, DockerCmd{Args: []string{"rmi", target}})
		if rmErr != nil {
			warnings = append(warnings, fmt.Sprintf("prune image %s failed: %s", target, cmp.Or(scrubStderr(rmOut.Stderr), rmErr.Error())))
			continue
		}
		pruned = append(pruned, target)
	}
	return pruned, warnings
}

func runtimeVolumeName(info ContainerInfo) string {
	for _, m := range info.Mounts {
		if m.Type == "volume" && m.Destination == runtimeDirDest && m.Name != "" {
			return m.Name
		}
	}
	return ""
}

func startRuntimeHold(ctx context.Context, runner DockerRunner, containerName, volName, image string) (release func(), ok bool, warn string) {
	holdName := containerName + "-runtime-hold"
	args := []string{
		"run", "-d", "--rm",
		"--name", holdName,
		"--entrypoint", "/bin/sleep",
		"--mount", "type=volume,source=" + volName + ",target=" + runtimeDirDest + ",readonly",
		image, "120",
	}
	out, err := runner.Run(ctx, DockerCmd{Args: args})
	if err != nil {
		return func() {}, false, fmt.Sprintf("start runtime hold container %s failed: %s", holdName, cmp.Or(scrubStderr(out.Stderr), err.Error()))
	}
	var once sync.Once
	release = func() {
		once.Do(func() {
			_, _ = runner.Run(context.WithoutCancel(ctx), DockerCmd{Args: []string{"rm", "-f", holdName}})
		})
	}
	return release, true, ""
}
