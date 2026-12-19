package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"time"

	"github.com/hanzhad/pr-auto-review/internal/daemon"
	"github.com/hanzhad/pr-auto-review/internal/model"
	"github.com/hanzhad/pr-auto-review/internal/scheduler"
)

func RunStatus(args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 && (args[0] == "--help" || args[0] == "-h" || args[0] == "help") {
		_, _ = io.WriteString(stdout, "Usage: auto-review status [--config <path>] [--vps-secrets] [--json]\n")
		return 0
	}
	_, bools, _, cfgPath, explicit, err := parseRepoCmd(args, []string{"--config"}, []string{"--json", "--vps-secrets"}, 0)
	if err != nil {
		return emitCLIResult(args, stdout, stderr, nil, "", nil, err)
	}
	cfg, _, store, err := openStoreForCLI(cfgPath, explicit, bools["--vps-secrets"], true, stderr)
	if err != nil {
		return emitCLIResult(args, stdout, stderr, nil, "", nil, err)
	}
	var snap model.StatusSnapshot
	if daemon.IsRunning(cfg.Secrets.RuntimeDir) {
		err = callDaemon(cfg.Secrets.RuntimeDir, 30*time.Second, "status.get", nil, &snap)
	} else {
		snap, err = scheduler.ReadStatus(cfg.Secrets.RuntimeDir)
	}
	if err != nil {
		return emitCLIResult(args, stdout, stderr, nil, "", store.Scrubber(), err)
	}
	out := fmt.Sprintf("phase=%s active=%d queued=%d\n", snap.Phase, len(snap.Active), len(snap.Queued))
	if HasJSONFlag(args) {
		b, _ := json.Marshal(struct {
			OK bool `json:"ok"`
			model.StatusSnapshot
		}{true, snap})
		out = string(b) + "\n"
	}
	_, _ = io.WriteString(stdout, store.Scrubber().Scrub(out))
	return 0
}
