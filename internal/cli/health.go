package cli

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/hanzhad/pr-auto-review/internal/daemon"
)

func RunHealth(args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 && (args[0] == "--help" || args[0] == "-h" || args[0] == "help") {
		_, _ = io.WriteString(stdout, "Usage: auto-review health [flags]\n")
		return 0
	}
	_, bools, _, cfgPath, explicit, err := parseRepoCmd(args, []string{"--config"}, []string{"--json", "--vps-secrets"}, 0)
	if err != nil {
		return emitCLIResult(args, stdout, stderr, nil, "", nil, err)
	}
	cfg, mode, store, err := openStoreForCLI(cfgPath, explicit, bools["--vps-secrets"], true, stderr)
	if err != nil {
		return emitCLIResult(args, stdout, stderr, nil, "", nil, err)
	}
	sc := store.Scrubber()
	var hp daemon.HealthPayload
	if mode != "vps" && daemon.IsRunning(cfg.Secrets.RuntimeDir) {
		err = callDaemon(cfg.Secrets.RuntimeDir, 30*time.Second, "health.get", nil, &hp)
		for i := range hp.Forges {
			hp.Forges[i].Error = sc.Scrub(hp.Forges[i].Error)
		}
		for i := range hp.Trackers {
			hp.Trackers[i].Error = sc.Scrub(hp.Trackers[i].Error)
		}
		for i := range hp.Harnesses {
			hp.Harnesses[i].Error = sc.Scrub(hp.Harnesses[i].Error)
		}
	} else {
		hp, err = daemon.EvaluateHealth(context.Background(), cfg, mode, cfg.Secrets.RuntimeDir, store, nil)
	}
	if err != nil {
		return emitCLIResult(args, stdout, stderr, nil, "", sc, err)
	}
	if HasJSONFlag(args) {
		WriteJSON(stdout, hp)
	} else {
		_, _ = io.WriteString(stdout, sc.Scrub(formatHealthText(hp)))
	}
	return 0
}

func formatHealthText(hp daemon.HealthPayload) string {
	var b strings.Builder
	fmt.Fprintf(&b, "mode=%s runtime_dir=%s\n", hp.Mode, hp.RuntimeDir)
	for _, st := range hp.Secrets {
		fmt.Fprintf(&b, "%s\tsource=%s\treadiness=%s\n", st.Name, st.Source, st.Readiness)
	}
	for _, fh := range hp.Forges {
		fmt.Fprintf(&b, "forge=%s\tkind=%s\tok=%v\tlogin=%s\terror=%s\n", fh.Profile, fh.Kind, fh.OK, fh.Login, fh.Error)
	}
	for _, th := range hp.Trackers {
		fmt.Fprintf(&b, "tracker=%s\tkind=%s\tok=%v\terror=%s\n", th.Profile, th.Kind, th.OK, th.Error)
	}
	for _, hh := range hp.Harnesses {
		if hh.FaultKind != "" {
			fmt.Fprintf(&b, "harness=%s\tkind=%s\tmodel=%s\tok=%v\tfaulted=%v\tfault_kind=%s\terror=%s\n", hh.Profile, hh.Kind, hh.Model, hh.OK, hh.Faulted, hh.FaultKind, hh.Error)
		} else {
			fmt.Fprintf(&b, "harness=%s\tkind=%s\tmodel=%s\tok=%v\tfaulted=%v\terror=%s\n", hh.Profile, hh.Kind, hh.Model, hh.OK, hh.Faulted, hh.Error)
		}
	}
	return b.String()
}
