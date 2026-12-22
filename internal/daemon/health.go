package daemon

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"time"

	"github.com/hanzhad/pr-auto-review/internal/forge"
	"github.com/hanzhad/pr-auto-review/internal/forge/github"
	"github.com/hanzhad/pr-auto-review/internal/harness"
	"github.com/hanzhad/pr-auto-review/internal/harness/factory"
	"github.com/hanzhad/pr-auto-review/internal/model"
	"github.com/hanzhad/pr-auto-review/internal/secret"
	trackerfactory "github.com/hanzhad/pr-auto-review/internal/tracker/factory"
)

type ForgeHealth struct {
	Profile string `json:"profile"`
	Kind    string `json:"kind"`
	OK      bool   `json:"ok"`
	Login   string `json:"login"`
	Error   string `json:"error"`
}
type TrackerHealth struct {
	Profile string `json:"profile"`
	Kind    string `json:"kind"`
	OK      bool   `json:"ok"`
	Error   string `json:"error"`
}
type HarnessHealth struct {
	Profile       string `json:"profile"`
	Kind          string `json:"kind"`
	Model         string `json:"model"`
	OK            bool   `json:"ok"`
	Faulted       bool   `json:"faulted"`
	FaultKind     string `json:"fault_kind,omitempty"`
	Cooldown      bool   `json:"cooldown,omitempty"`
	CooldownUntil string `json:"cooldown_until,omitempty"`
	Error         string `json:"error"`
}
type HealthPayload struct {
	OK         bool            `json:"ok"`
	Mode       string          `json:"mode"`
	RuntimeDir string          `json:"runtime_dir"`
	Secrets    []secret.Status `json:"secrets"`
	Forges     []ForgeHealth   `json:"forges"`
	Trackers   []TrackerHealth `json:"trackers,omitempty"`
	Harnesses  []HarnessHealth `json:"harnesses,omitempty"`
}

func EvaluateHealth(ctx context.Context, cfg model.Config, mode, runtimeDir string, store secret.Store, forgeFn func(context.Context, model.Config, model.RepoConfig) (forge.Forge, error)) (HealthPayload, error) {
	ctx, sc := cmp.Or(ctx, context.Background()), harness.ScrubberOf(store)
	var secNames, forgeNames, harnessNames []string
	for name, p := range cfg.Auth {
		for _, s := range []string{p.PrivateKeySecret, p.TokenSecret} {
			if s != "" && !slices.Contains(secNames, s) {
				secNames = append(secNames, s)
			}
		}
		switch strings.ToLower(strings.TrimSpace(p.Kind)) {
		case "github-pat", "github-app":
			forgeNames = append(forgeNames, name)
		case "claude-code", "claude", "agy", "antigravity":
			harnessNames = append(harnessNames, name)
		}
	}
	slices.Sort(secNames)
	slices.Sort(forgeNames)
	slices.Sort(harnessNames)
	statuses, err := store.Status(ctx, secNames)
	forges := make([]ForgeHealth, 0, len(forgeNames))
	for _, name := range forgeNames {
		prof := cfg.Auth[name]
		fh, pCtx, cancel := ForgeHealth{Profile: name, Kind: prof.Kind}, context.Context(nil), context.CancelFunc(nil)
		pCtx, cancel = context.WithTimeout(ctx, 5*time.Second)
		fg, fErr := forge.Forge(nil), error(nil)
		if forgeFn != nil {
			fg, fErr = forgeFn(pCtx, cfg, model.RepoConfig{Forge: "github", ForgeAuth: name})
		} else {
			fg, fErr = github.New(prof, store, nil)
		}
		if fErr == nil {
			if fErr = fg.Health(pCtx, ""); fErr == nil {
				if id, wErr := fg.WhoAmI(pCtx); wErr != nil {
					fErr = wErr
				} else {
					fh.Login = id.Login
				}
			}
		}
		cancel()
		if fh.OK = fErr == nil; !fh.OK {
			fh.Error = sc.Scrub(fErr.Error())
		}
		forges = append(forges, fh)
	}
	return HealthPayload{OK: true, Mode: mode, RuntimeDir: runtimeDir, Secrets: statuses, Forges: forges, Trackers: probeTrackerHealth(ctx, cfg, store, sc), Harnesses: probeHarnessHealth(ctx, runtimeDir, cfg, harnessNames, store, sc)}, err
}

func probeTrackerHealth(ctx context.Context, cfg model.Config, store secret.Store, sc *secret.Scrubber) []TrackerHealth {
	type target struct{ profile, kind string }
	var targets []target
	seen := map[string]bool{}
	add := func(kind, profName string) {
		if (kind == "github-issues" || kind == "linear") && profName != "" && !seen[profName+":"+kind] {
			seen[profName+":"+kind], targets = true, append(targets, target{profName, kind})
		}
	}
	if len(cfg.Repos) == 0 {
		add(cfg.Defaults.Tracker, cmp.Or(cfg.Defaults.TrackerAuth, map[bool]string{true: cfg.Defaults.ForgeAuth}[cfg.Defaults.Tracker == "github-issues"]))
	} else {
		add(cfg.Defaults.Tracker, cfg.Defaults.TrackerAuth)
		for _, r := range cfg.Repos {
			tk := cmp.Or(r.Tracker, cfg.Defaults.Tracker)
			add(tk, cmp.Or(r.TrackerAuth, cfg.Defaults.TrackerAuth, map[bool]string{true: cmp.Or(r.ForgeAuth, cfg.Defaults.ForgeAuth)}[tk == "github-issues"]))
		}
	}
	slices.SortFunc(targets, func(a, b target) int { return cmp.Compare(a.profile, b.profile) })
	out := make([]TrackerHealth, 0, len(targets))
	for _, tgt := range targets {
		th := TrackerHealth{Profile: tgt.profile, Kind: tgt.kind}
		tr, tErr := trackerfactory.New(tgt.kind, cfg.Auth[tgt.profile], store, nil)
		if tErr == nil {
			tCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			tErr = tr.Health(tCtx)
			cancel()
		}
		if th.OK = tErr == nil; !th.OK {
			th.Error = sc.Scrub(tErr.Error())
		}
		out = append(out, th)
	}
	return out
}

func probeHarnessHealth(ctx context.Context, runtimeDir string, cfg model.Config, names []string, store secret.Store, sc *secret.Scrubber) []HarnessHealth {
	out := make([]HarnessHealth, 0, len(names))
	now := time.Now()
	for _, name := range names {
		prof, models := cfg.Auth[name], []string(nil)
		addM := func(m string) {
			if !slices.Contains(models, m) {
				models = append(models, m)
			}
		}
		for _, rt := range cfg.Defaults.Routes {
			if rt.HarnessAuth == name {
				addM(rt.EffectiveModel())
			}
		}
		if cfg.Defaults.HarnessAuth == name && len(cfg.Defaults.Routes) == 0 {
			addM(cfg.Defaults.Model)
		}
		for _, r := range cfg.Repos {
			for _, rt := range r.Routes {
				if rt.HarnessAuth == name {
					addM(rt.EffectiveModel())
				}
			}
			if len(r.Routes) == 0 && cmp.Or(r.Harness, cfg.Defaults.Harness) == prof.Kind && cmp.Or(r.HarnessAuth, cfg.Defaults.HarnessAuth) == name {
				addM(cmp.Or(r.Model, cfg.Defaults.Model))
			}
		}
		if len(models) == 0 {
			addM(map[bool]string{true: cfg.Defaults.Model}[prof.Kind == cfg.Defaults.Harness || cfg.Defaults.Harness == ""])
		}
		credKey := harness.CredKey(prof.TokenSecret, store)
		for _, m := range models {
			hh := HarnessHealth{Profile: name, Kind: prof.Kind, Model: m}
			if h, err := factory.New(prof, store, ""); err != nil {
				hh.Error = sc.Scrub(err.Error())
			} else if rm, err := h.ResolveModel(cmp.Or(m, h.DefaultModel())); err != nil {
				hh.Model, hh.Error = cmp.Or(m, h.DefaultModel()), sc.Scrub(err.Error())
			} else if authF, authFaulted, afErr := harness.ActiveAuthFault(runtimeDir, name, h.Name(), credKey); afErr != nil {
				hh.Model, hh.Error = rm.Alias, sc.Scrub(afErr.Error())
			} else if authFaulted {
				hh.Model, hh.Faulted, hh.FaultKind, hh.Error = rm.Alias, true, harness.FaultKindAuth, cmp.Or(sc.Scrub(authF.Reason), "latched authentication fault")
			} else if fault, faulted, fErr := harness.ActiveFault(runtimeDir, h.Name(), rm.ID, credKey); fErr != nil {
				hh.Model, hh.Error = rm.Alias, sc.Scrub(fErr.Error())
			} else if faulted {
				hh.Model, hh.Faulted, hh.FaultKind, hh.Error = rm.Alias, true, harness.FaultKindAuth, cmp.Or(sc.Scrub(fault.Reason), "latched authentication fault")
			} else if mFault, mFaulted, mErr := harness.ActiveModelFault(runtimeDir, h.Name(), rm.ID); mErr != nil {
				hh.Model, hh.Error = rm.Alias, sc.Scrub(mErr.Error())
			} else if mFaulted {
				hh.Model, hh.Faulted, hh.FaultKind, hh.Error = rm.Alias, true, harness.FaultKindModelInvalid, cmp.Or(sc.Scrub(mFault.Reason), "latched model fault")
			} else if cd, cdActive, cdErr := findActiveCooldown(runtimeDir, name, h.Name(), m, rm.Alias, rm.ID, now); cdErr != nil {
				hh.Model, hh.Error = rm.Alias, sc.Scrub(cdErr.Error())
			} else if cdActive {
				hh.Model, hh.Cooldown, hh.CooldownUntil, hh.Error = rm.Alias, true, cd.Until.UTC().Format(time.RFC3339), cmp.Or(sc.Scrub(cd.Reason), "route cooldown active")
			} else {
				hh.Model = rm.Alias
				pCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
				if err := h.Probe(pCtx); err != nil {
					hh.Error = sc.Scrub(err.Error())
				} else {
					hh.OK = true
				}
				cancel()
			}
			out = append(out, hh)
		}
	}
	return out
}

func findActiveCooldown(runtimeDir, harnessAuth, harnessName, rawModel, alias, modelID string, now time.Time) (harness.Cooldown, bool, error) {
	var candidates []string
	for _, c := range []string{modelID, alias, rawModel} {
		if c != "" && !slices.Contains(candidates, c) {
			candidates = append(candidates, c)
		}
	}
	for _, c := range candidates {
		cd, ok, err := harness.ActiveCooldown(runtimeDir, harnessAuth, harnessName, c, now)
		if err != nil || ok {
			return cd, ok, err
		}
	}
	return harness.Cooldown{}, false, nil
}
