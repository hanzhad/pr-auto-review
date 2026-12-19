package cli

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/hanzhad/pr-auto-review/internal/daemon"
	"github.com/hanzhad/pr-auto-review/internal/forge/github"
	"github.com/hanzhad/pr-auto-review/internal/harness"
	"github.com/hanzhad/pr-auto-review/internal/harness/factory"
	"github.com/hanzhad/pr-auto-review/internal/model"
	"github.com/hanzhad/pr-auto-review/internal/secret"
	"github.com/hanzhad/pr-auto-review/internal/tracker"
	trackerfactory "github.com/hanzhad/pr-auto-review/internal/tracker/factory"
)

type forgeHealth struct {
	Profile string `json:"profile"`
	Kind    string `json:"kind"`
	OK      bool   `json:"ok"`
	Login   string `json:"login"`
	Error   string `json:"error"`
}

type trackerHealth struct {
	Profile string `json:"profile"`
	Kind    string `json:"kind"`
	OK      bool   `json:"ok"`
	Error   string `json:"error"`
}

type harnessHealth struct {
	Profile string `json:"profile"`
	Kind    string `json:"kind"`
	Model   string `json:"model"`
	OK      bool   `json:"ok"`
	Faulted bool   `json:"faulted"`
	Error   string `json:"error"`
}

type healthPayload struct {
	OK         bool            `json:"ok"`
	Mode       string          `json:"mode"`
	RuntimeDir string          `json:"runtime_dir"`
	Secrets    []secret.Status `json:"secrets"`
	Forges     []forgeHealth   `json:"forges"`
	Trackers   []trackerHealth `json:"trackers,omitempty"`
	Harnesses  []harnessHealth `json:"harnesses,omitempty"`
}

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
	if mode != "vps" && daemon.IsRunning(cfg.Secrets.RuntimeDir) {
		var hp healthPayload
		if err := callDaemon(cfg.Secrets.RuntimeDir, 30*time.Second, "health.get", nil, &hp); err != nil {
			return emitCLIResult(args, stdout, stderr, nil, "", sc, err)
		}
		for i := range hp.Forges {
			hp.Forges[i].Error = sc.Scrub(hp.Forges[i].Error)
		}
		for i := range hp.Trackers {
			hp.Trackers[i].Error = sc.Scrub(hp.Trackers[i].Error)
		}
		for i := range hp.Harnesses {
			hp.Harnesses[i].Error = sc.Scrub(hp.Harnesses[i].Error)
		}
		if HasJSONFlag(args) {
			WriteJSON(stdout, hp)
		} else {
			_, _ = io.WriteString(stdout, sc.Scrub(formatHealthText(hp)))
		}
		return 0
	}
	var names, forgeNames, harnessNames []string
	for name, p := range cfg.Auth {
		for _, s := range []string{p.PrivateKeySecret, p.TokenSecret} {
			if s != "" && !slices.Contains(names, s) {
				names = append(names, s)
			}
		}
		if p.Kind == "github-pat" || p.Kind == "github-app" {
			forgeNames = append(forgeNames, name)
		}
		if isHarnessKind(p.Kind) {
			harnessNames = append(harnessNames, name)
		}
	}
	slices.Sort(names)
	slices.Sort(forgeNames)
	slices.Sort(harnessNames)
	statuses, err := store.Status(context.Background(), names)
	var b strings.Builder
	fmt.Fprintf(&b, "mode=%s runtime_dir=%s\n", mode, cfg.Secrets.RuntimeDir)
	for _, st := range statuses {
		fmt.Fprintf(&b, "%s\tsource=%s\treadiness=%s\n", st.Name, st.Source, st.Readiness)
	}
	forges := make([]forgeHealth, 0, len(forgeNames))
	for _, name := range forgeNames {
		prof := cfg.Auth[name]
		fh := forgeHealth{Profile: name, Kind: prof.Kind}
		fg, pErr := github.New(prof, store, nil)
		if pErr == nil {
			pCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			var id model.Identity
			if pErr = fg.Health(pCtx, ""); pErr == nil {
				if id, pErr = fg.WhoAmI(pCtx); pErr == nil {
					fh.Login = id.Login
				}
			}
			cancel()
		}
		if fh.OK = pErr == nil; !fh.OK {
			fh.Error = sc.Scrub(pErr.Error())
		}
		forges = append(forges, fh)
		fmt.Fprintf(&b, "forge=%s\tkind=%s\tok=%v\tlogin=%s\terror=%s\n", fh.Profile, fh.Kind, fh.OK, fh.Login, fh.Error)
	}
	trackers := probeTrackerHealth(cfg, store, sc, &b)
	harnesses := probeHarnessHealth(cfg, harnessNames, store, sc, &b)
	return emitCLIResult(args, stdout, stderr, map[string]any{
		"ok":          true,
		"mode":        mode,
		"runtime_dir": cfg.Secrets.RuntimeDir,
		"secrets":     statuses,
		"forges":      forges,
		"trackers":    trackers,
		"harnesses":   harnesses,
	}, b.String(), sc, err)
}

func formatHealthText(hp healthPayload) string {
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
		fmt.Fprintf(&b, "harness=%s\tkind=%s\tmodel=%s\tok=%v\tfaulted=%v\terror=%s\n", hh.Profile, hh.Kind, hh.Model, hh.OK, hh.Faulted, hh.Error)
	}
	return b.String()
}

func probeTrackerHealth(cfg model.Config, store secret.Store, sc *secret.Scrubber, b *strings.Builder) []trackerHealth {
	type trackerTarget struct{ profile, kind string }
	var trackerTargets []trackerTarget
	seenTracker := map[string]bool{}
	addTracker := func(kind, profName string) {
		if (kind == "github-issues" || kind == "linear") && profName != "" && !seenTracker[profName+":"+kind] {
			seenTracker[profName+":"+kind] = true
			trackerTargets = append(trackerTargets, trackerTarget{profile: profName, kind: kind})
		}
	}
	if len(cfg.Repos) == 0 {
		tAuth := cfg.Defaults.TrackerAuth
		if tAuth == "" && cfg.Defaults.Tracker == "github-issues" {
			tAuth = cfg.Defaults.ForgeAuth
		}
		addTracker(cfg.Defaults.Tracker, tAuth)
	} else {
		if cfg.Defaults.TrackerAuth != "" {
			addTracker(cfg.Defaults.Tracker, cfg.Defaults.TrackerAuth)
		}
		for _, r := range cfg.Repos {
			tKind := cmp.Or(r.Tracker, cfg.Defaults.Tracker)
			tAuth := cmp.Or(r.TrackerAuth, cfg.Defaults.TrackerAuth)
			if tAuth == "" && tKind == "github-issues" {
				tAuth = cmp.Or(r.ForgeAuth, cfg.Defaults.ForgeAuth)
			}
			addTracker(tKind, tAuth)
		}
	}
	slices.SortFunc(trackerTargets, func(a, b trackerTarget) int {
		return cmp.Compare(a.profile, b.profile)
	})
	trackers := make([]trackerHealth, 0, len(trackerTargets))
	for _, tgt := range trackerTargets {
		th := trackerHealth{Profile: tgt.profile, Kind: tgt.kind}
		var tr tracker.Tracker
		var tErr error
		tr, tErr = trackerfactory.New(tgt.kind, cfg.Auth[tgt.profile], store, nil)
		if tErr == nil {
			tCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			tErr = tr.Health(tCtx)
			cancel()
		}
		if th.OK = tErr == nil; !th.OK {
			th.Error = sc.Scrub(tErr.Error())
		}
		trackers = append(trackers, th)
		fmt.Fprintf(b, "tracker=%s\tkind=%s\tok=%v\terror=%s\n", th.Profile, th.Kind, th.OK, th.Error)
	}
	return trackers
}

func probeHarnessHealth(cfg model.Config, harnessNames []string, store secret.Store, sc *secret.Scrubber, b *strings.Builder) []harnessHealth {
	harnesses := make([]harnessHealth, 0, len(harnessNames))
	for _, name := range harnessNames {
		prof := cfg.Auth[name]
		for _, modelName := range modelsForHarnessProfile(cfg, name, prof) {
			hh := evaluateHarnessHealth(cfg.Secrets.RuntimeDir, name, prof, modelName, store, sc)
			harnesses = append(harnesses, hh)
			fmt.Fprintf(b, "harness=%s\tkind=%s\tmodel=%s\tok=%v\tfaulted=%v\terror=%s\n",
				hh.Profile, hh.Kind, hh.Model, hh.OK, hh.Faulted, hh.Error)
		}
	}
	return harnesses
}

func evaluateHarnessHealth(runtimeDir, name string, prof model.AuthProfile, modelName string, store secret.Store, sc *secret.Scrubber) harnessHealth {
	hh := harnessHealth{Profile: name, Kind: prof.Kind, Model: modelName}
	h, err := factory.New(prof, store, "")
	if err != nil {
		hh.Error = sc.Scrub(err.Error())
		return hh
	}
	hh.Model = cmp.Or(modelName, h.DefaultModel())
	rm, err := h.ResolveModel(hh.Model)
	if err != nil {
		hh.Error = sc.Scrub(err.Error())
		return hh
	}
	hh.Model = rm.Alias
	credKey := harness.CredKey(prof.TokenSecret, store)
	fault, faulted, fErr := harness.ActiveFault(runtimeDir, h.Name(), rm.ID, credKey)
	if fErr != nil {
		hh.Error = sc.Scrub(fErr.Error())
		return hh
	}
	if faulted {
		hh.Faulted = true
		hh.Error = cmp.Or(sc.Scrub(fault.Reason), "latched authentication fault")
		return hh
	}
	pCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := h.Probe(pCtx); err != nil {
		hh.Error = sc.Scrub(err.Error())
		return hh
	}
	hh.OK = true
	return hh
}

func modelsForHarnessProfile(cfg model.Config, profile string, prof model.AuthProfile) []string {
	var models []string
	add := func(m string) {
		if !slices.Contains(models, m) {
			models = append(models, m)
		}
	}
	if cfg.Defaults.HarnessAuth == profile {
		add(cfg.Defaults.Model)
	}
	for _, r := range cfg.Repos {
		if cmp.Or(r.Harness, cfg.Defaults.Harness) == prof.Kind && cmp.Or(r.HarnessAuth, cfg.Defaults.HarnessAuth) == profile {
			add(cmp.Or(r.Model, cfg.Defaults.Model))
		}
	}
	if len(models) == 0 {
		if prof.Kind == cfg.Defaults.Harness || cfg.Defaults.Harness == "" {
			add(cfg.Defaults.Model)
		} else {
			add("")
		}
	}
	return models
}

func isHarnessKind(kind string) bool {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "claude-code", "claude", "agy", "antigravity":
		return true
	default:
		return false
	}
}
