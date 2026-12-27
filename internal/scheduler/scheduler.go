package scheduler

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hanzhad/pr-auto-review/internal/config"
	"github.com/hanzhad/pr-auto-review/internal/forge"
	"github.com/hanzhad/pr-auto-review/internal/forge/github"
	"github.com/hanzhad/pr-auto-review/internal/gitops"
	"github.com/hanzhad/pr-auto-review/internal/harness"
	"github.com/hanzhad/pr-auto-review/internal/harness/factory"
	"github.com/hanzhad/pr-auto-review/internal/model"
	"github.com/hanzhad/pr-auto-review/internal/prompt"
	"github.com/hanzhad/pr-auto-review/internal/review"
	"github.com/hanzhad/pr-auto-review/internal/secret"
	trackerfactory "github.com/hanzhad/pr-auto-review/internal/tracker/factory"
)

type Options struct {
	Store         secret.Store
	Now           func() time.Time
	AvailMemoryMB func() (int, bool)
	ForgeFactory  func(context.Context, model.Config, model.RepoConfig, secret.Store) (forge.Forge, error)
	ReviewFunc    func(context.Context, review.RunRequest) (review.RunResult, error)
}
type Scheduler struct {
	opts          Options
	tickMu        sync.Mutex
	startedAt     string
	repos         map[string]*repoState
	recentResults map[string]model.RecentResult
}
type repoState struct {
	etag, sig string
	openPRs   []model.PullRequest
	ciPending map[int]bool
	prCache   map[int]prEntry
}
type prEntry struct {
	sha         string
	baseRef     string
	at          time.Time
	revs        []model.Review
	skipDecided bool
	retargeted  bool
	reReview    *reReviewTrigger
}
type reviewMatch struct {
	exactMatch       bool
	exactCount       int
	latestExactState string
	latestExactAt    time.Time
	latestDismissed  bool
	lastSHA          string
	lastState        string
	lastAt           time.Time
}
type reviewJob struct {
	r        model.RepoConfig
	idx      int
	pr       model.PullRequest
	fg       forge.Forge
	reReview *reReviewTrigger
}
type daemonLock struct{ *os.File }

func (l daemonLock) Close() error { return errors.Join(flockUnlock(l.Fd()), l.File.Close()) }
func New(opts Options) *Scheduler {
	if opts.AvailMemoryMB == nil {
		opts.AvailMemoryMB = readProcMemMB
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	return &Scheduler{opts: opts, startedAt: opts.Now().UTC().Format(time.RFC3339), repos: map[string]*repoState{}, recentResults: map[string]model.RecentResult{}}
}

func (s *Scheduler) now() time.Time {
	if s.opts.Now != nil {
		return s.opts.Now()
	}
	return time.Now()
}

type resolvedRoute struct {
	cfg     model.RouteConfig
	prof    model.AuthProfile
	hName   string
	modID   string
	effMod  string
	credKey string
}

func (s *Scheduler) resolveRoute(cfg model.Config, rt model.RouteConfig) resolvedRoute {
	hProf := cmp.Or(cfg.Auth[rt.HarnessAuth], model.AuthProfile{Kind: rt.Harness})
	effMod := rt.EffectiveModel()
	hName, modID := cmp.Or(hProf.Kind, rt.Harness), effMod
	if h, hErr := factory.New(hProf, s.opts.Store, ""); hErr == nil {
		hName = h.Name()
		if rm, rErr := h.ResolveModel(cmp.Or(effMod, h.DefaultModel())); rErr == nil {
			modID = rm.ID
		}
	}
	return resolvedRoute{
		cfg:     rt,
		prof:    hProf,
		hName:   hName,
		modID:   modID,
		effMod:  effMod,
		credKey: harness.CredKey(hProf.TokenSecret, s.opts.Store),
	}
}

func (s *Scheduler) routeBlocked(rtDir string, rr resolvedRoute, now time.Time) bool {
	if _, ok, err := harness.ActiveAuthFault(rtDir, rr.cfg.HarnessAuth, rr.hName, rr.credKey); err == nil && ok {
		return true
	}
	if _, ok, err := harness.ActiveFault(rtDir, rr.hName, rr.modID, rr.credKey); err == nil && ok {
		return true
	}
	if _, ok, err := harness.ActiveModelFault(rtDir, rr.hName, rr.modID); err == nil && ok {
		return true
	}
	if _, ok, err := harness.ActiveCooldown(rtDir, rr.cfg.HarnessAuth, rr.hName, rr.effMod, now); err == nil && ok {
		return true
	}
	if rr.modID != rr.effMod {
		if _, ok, err := harness.ActiveCooldown(rtDir, rr.cfg.HarnessAuth, rr.hName, rr.modID, now); err == nil && ok {
			return true
		}
	}
	return false
}
func AcquireDaemonLock(rtDir string) (io.Closer, error) {
	if err := secret.EnsureRuntimeDir(rtDir); err != nil {
		return nil, err
	}
	return tryLock(rtDir, os.O_CREATE|os.O_RDWR)
}
func ReadStatus(rtDir string) (model.StatusSnapshot, error) {
	out := model.StatusSnapshot{Phase: "stopped", Active: []model.ActiveReview{}, Queued: []model.QueuedPR{}}
	if info, err := os.Lstat(rtDir); strings.TrimSpace(rtDir) == "" || (err == nil && (info.Mode()&os.ModeSymlink != 0 || !info.IsDir())) || (err != nil && !errors.Is(err, os.ErrNotExist)) {
		return out, cmp.Or(err, errors.New("invalid runtime_dir"))
	}
	p := filepath.Join(rtDir, "status.json")
	if err := checkReg(p); err != nil {
		return out, err
	}
	if data, err := os.ReadFile(p); errors.Is(err, os.ErrNotExist) {
		return out, nil
	} else if err != nil || json.Unmarshal(data, &out) != nil {
		return out, cmp.Or(err, errors.New("invalid status.json"))
	}
	if l, err := tryLock(rtDir, os.O_RDWR); err == nil {
		_ = l.Close()
	} else if !errors.Is(err, os.ErrNotExist) {
		return out, nil
	}
	out.Phase, out.Active = "stopped", []model.ActiveReview{}
	return out, nil
}
func (s *Scheduler) InvalidateETags() {
	s.tickMu.Lock()
	defer s.tickMu.Unlock()
	for _, rc := range s.repos {
		if rc != nil {
			rc.etag = ""
		}
	}
}
func (s *Scheduler) Tick(ctx context.Context, cfg model.Config) (model.StatusSnapshot, error) {
	ctx = cmp.Or(ctx, context.Background())
	s.tickMu.Lock()
	defer s.tickMu.Unlock()
	rtDir := cmp.Or(cfg.Secrets.RuntimeDir, config.DefaultRuntimeDir())
	if err := secret.EnsureRuntimeDir(rtDir); err != nil {
		return model.StatusSnapshot{}, err
	}
	sc, conc := harness.ScrubberOf(s.opts.Store), cmp.Or(cfg.Concurrency, 2)
	iv, _ := time.ParseDuration(cfg.Interval)
	snap := model.StatusSnapshot{Phase: "idle", Active: []model.ActiveReview{}, Queued: []model.QueuedPR{}, IntervalS: max(1, int(cmp.Or(iv, 180*time.Second)/time.Second)), StartedAt: s.startedAt, LastTickAt: nowUTC(), TickErrors: map[string]model.TickError{}, RecentResults: maps.Clone(s.recentResults)}
	enabled := slices.DeleteFunc(slices.Clone(cfg.Repos), func(r model.RepoConfig) bool { return r.Paused })
	if len(enabled) == 0 {
		return snap, writeJSON(rtDir, "status.json", snap)
	}
	snap.Phase = "running"
	cursor, cp := -1, filepath.Join(rtDir, "cursor")
	if b, err := os.ReadFile(cp); err == nil && checkReg(cp) == nil {
		if n, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && n >= 0 {
			cursor = n
		}
	}
	startIdx, selected := (cursor+1)%len(enabled), []reviewJob(nil)
	for off := range enabled {
		idx := (startIdx + off) % len(enabled)
		jobs, rl, err := s.pollRepo(ctx, cfg, rtDir, enabled[idx], idx)
		snap.RateLimit = cmp.Or(rl, snap.RateLimit)
		if err != nil {
			snap.TickErrors[enabled[idx].Repo] = model.TickError{ErrorKind: "poll_failed", Reason: sc.Scrub(err.Error()), At: nowUTC()}
		} else {
			selected = append(selected, jobs...)
		}
	}
	memCap, keep := conc, min(len(selected), cmp.Or(cfg.SlotsPerTick, conc))
	if avail, ok := s.opts.AvailMemoryMB(); ok && avail < cfg.MemoryFloorMB {
		memCap, keep = 0, 0
	} else if ok {
		memCap = max(1, (avail-cfg.MemoryFloorMB)/max(1, cfg.ReviewMemoryMB))
	}
	for _, q := range selected[keep:] {
		snap.Queued = append(snap.Queued, model.QueuedPR{Repo: q.r.Repo, PR: q.pr.Number})
	}
	cursorIdx := startIdx
	if selected = selected[:keep]; len(selected) > 0 {
		cursorIdx = selected[len(selected)-1].idx
	}
	for _, job := range selected {
		if job.reReview != nil {
			if rc := s.repos[strings.ToLower(job.r.Repo)]; rc != nil {
				if ce, ok := rc.prCache[job.pr.Number]; ok {
					ce.reReview = nil
					rc.prCache[job.pr.Number] = ce
				}
			}
		}
	}
	if err := writeAtomic(rtDir, "cursor", []byte(strconv.Itoa(cursorIdx)+"\n")); err != nil {
		return snap, err
	}
	sem, mu, wg := make(chan struct{}, max(1, min(conc, memCap, len(selected)))), sync.Mutex{}, sync.WaitGroup{}
	for _, job := range selected {
		sem <- struct{}{}
		wg.Add(1)
		go s.execJob(ctx, cfg, sc, rtDir, &snap, &mu, sem, &wg, job)
	}
	wg.Wait()
	faults, cooldowns := s.collectFaultsAndCooldowns(cfg, rtDir, sc, s.now())
	snap.Phase, snap.Active, snap.RecentResults, snap.Faults, snap.Cooldowns = "idle", []model.ActiveReview{}, maps.Clone(s.recentResults), faults, cooldowns
	return snap, writeJSON(rtDir, "status.json", snap)
}
func (s *Scheduler) pollRepo(ctx context.Context, cfg model.Config, rtDir string, r model.RepoConfig, idx int) ([]reviewJob, *model.RateLimitInfo, error) {
	rc := s.repos[strings.ToLower(r.Repo)]
	if rc == nil {
		rc = &repoState{ciPending: map[int]bool{}, prCache: map[int]prEntry{}}
		s.repos[strings.ToLower(r.Repo)] = rc
	}
	d := cfg.Defaults
	fAuth, mod := cmp.Or(r.ForgeAuth, d.ForgeAuth), cmp.Or(r.Model, d.Model)
	revAll, selfRev, skipBots, ciGate := pickB(r.ReviewAll, d.ReviewAll), pickB(r.SelfReview, d.SelfReview), pickB(r.SkipBots, d.SkipBots), pickB(r.CIGate, d.CIGate == nil || *d.CIGate)
	skipBr, skipLbl := d.SkipBranches, d.SkipLabels
	if r.SkipBranches != nil {
		skipBr = r.SkipBranches
	}
	if r.SkipLabels != nil {
		skipLbl = r.SkipLabels
	}
	fg, id, err := forge.Forge(nil), model.Identity{}, error(nil)
	if s.opts.ForgeFactory != nil {
		fg, err = s.opts.ForgeFactory(ctx, cfg, r, s.opts.Store)
	} else if cmp.Or(r.Forge, d.Forge) == "github" && fAuth != "" {
		fg, err = github.New(cfg.Auth[fAuth], s.opts.Store, nil)
	} else {
		err = errors.New("no github forge_auth configured")
	}
	if err == nil {
		id, err = fg.WhoAmI(ctx)
	}
	if err != nil {
		return nil, nil, err
	}
	listOpts := forge.ListOptions{PerPage: 100}
	if !id.IsApp && !revAll {
		listOpts.Assignee = id.Login
	}
	routes := config.EffectiveRoutes(cfg, r)
	sig := fmt.Sprintf("%s|%s|%s|%s|%v|%s|%v|%v|%v|%v|%v|%v", r.Repo, fAuth, harness.CredKey(cmp.Or(cfg.Auth[fAuth].TokenSecret, cfg.Auth[fAuth].PrivateKeySecret), s.opts.Store), mod, routes, listOpts.Assignee, revAll, selfRev, skipBots, ciGate, skipBr, skipLbl)
	if rc.sig != sig {
		rc.etag, rc.sig = "", sig
	}
	res, err := fg.ListOpenPRs(ctx, r.Repo, listOpts, rc.etag)
	if err != nil {
		return nil, nil, err
	}
	if res.NotModified {
		for i, p := range rc.openPRs {
			if rc.ciPending[p.Number] {
				if fresh, gErr := fg.GetPR(ctx, r.Repo, p.Number); gErr == nil {
					delete(rc.ciPending, p.Number)
					rc.openPRs[i] = fresh
				}
			}
		}
	} else {
		rc.etag, rc.openPRs = res.ETag, res.PRs
		maps.DeleteFunc(rc.prCache, func(n int, _ prEntry) bool {
			return !slices.ContainsFunc(res.PRs, func(p model.PullRequest) bool { return p.Number == n })
		})
	}
	now := s.now()
	fault := len(routes) > 0
	for _, rt := range routes {
		if !s.routeBlocked(rtDir, s.resolveRoute(cfg, rt), now) {
			fault = false
			break
		}
	}
	var jobs []reviewJob
	for _, pr := range rc.openPRs {
		if pr.IsDraft || review.MatchesAnyGlob(pr.HeadRef, skipBr) || (skipBots && pr.AuthorIsBot) || (!selfRev && strings.EqualFold(pr.Author, id.Login)) || slices.ContainsFunc(pr.Labels, func(l string) bool {
			return strings.EqualFold(l, "no-review") || slices.ContainsFunc(skipLbl, func(s string) bool { return strings.EqualFold(l, s) })
		}) {
			continue
		}
		cached, hasCached := rc.prCache[pr.Number]
		sameSnap := hasCached && cached.sha == pr.HeadSHA && cached.baseRef == pr.BaseRef && (res.NotModified || cached.at.Equal(pr.UpdatedAt))
		retargeted := hasCached && (cached.retargeted || (cached.baseRef != "" && cached.baseRef != pr.BaseRef))
		rr, hasRR := s.recentResults[fmt.Sprintf("%s#%d", r.Repo, pr.Number)]
		malformedBlocked := hasRR && rr.SHA == pr.HeadSHA && rr.ErrorKind == "malformed_verdict" && !rr.Retryable
		if hasRR && rr.SHA == pr.HeadSHA && cached.reReview == nil && sameSnap && !rr.Retryable && rr.ErrorKind != "auth_fault" && rr.ErrorKind != "model_invalid" {
			continue
		}
		if sameSnap && cached.skipDecided && cached.reReview == nil {
			continue
		}
		revs := cached.revs
		if !sameSnap {
			if revs, err = fg.ListReviews(ctx, r.Repo, pr.Number); err != nil {
				return nil, &res.RateLimit, err
			}
			cached = prEntry{sha: pr.HeadSHA, baseRef: pr.BaseRef, at: pr.UpdatedAt, revs: revs, retargeted: retargeted}
			rc.prCache[pr.Number] = cached
		}
		rm := classifyReviews(revs, id.Login, pr.HeadSHA)
		fetchReReview := func(since time.Time) (*reReviewTrigger, error) {
			rcList, rcErr := fg.ListReviewComments(ctx, r.Repo, pr.Number)
			icList, icErr := fg.ListIssueComments(ctx, r.Repo, pr.Number)
			if tErr := cmp.Or(rcErr, icErr); tErr != nil {
				return nil, tErr
			}
			return findReReviewTrigger(rcList, icList, since, id), nil
		}
		if malformedBlocked {
			if !sameSnap {
				malformedAt, parseErr := time.Parse(time.RFC3339, rr.At)
				if parseErr != nil {
					continue
				}
				trig, tErr := fetchReReview(malformedAt)
				if tErr != nil {
					return nil, &res.RateLimit, tErr
				}
				cached.reReview = trig
				rc.prCache[pr.Number] = cached
			}
			if cached.reReview == nil {
				continue
			}
		} else if !sameSnap && rm.exactMatch && rm.exactCount <= maxReReviewsPerSHA && !strings.EqualFold(rm.latestExactState, "APPROVED") {
			trig, tErr := fetchReReview(rm.latestExactAt)
			if tErr != nil {
				return nil, &res.RateLimit, tErr
			}
			cached.reReview = trig
			rc.prCache[pr.Number] = cached
		}
		var pendingReReview *reReviewTrigger
		if rm.exactMatch {
			if cached.reReview == nil {
				if cached.retargeted {
					cached.retargeted = false
					rc.prCache[pr.Number] = cached
				}
				continue
			}
			pendingReReview = cached.reReview
		} else {
			pendingReReview = cached.reReview
		}
		if pendingReReview == nil && !rm.latestDismissed && !retargeted && rm.lastSHA != "" && skipByTreeOrPatchID(ctx, fg, r.Repo, pr, rm.lastSHA) {
			if !sameSnap && !strings.EqualFold(rm.lastState, "APPROVED") {
				trig, tErr := fetchReReview(rm.lastAt)
				if tErr != nil {
					return nil, &res.RateLimit, tErr
				}
				cached.reReview = trig
				rc.prCache[pr.Number] = cached
				pendingReReview = trig
			}
			if pendingReReview == nil {
				cached.skipDecided = true
				rc.prCache[pr.Number] = cached
				continue
			}
		}
		if pendingReReview == nil && !retargeted && rm.lastSHA != "" {
			if ok, err := fg.OnlyBaseMergesSince(ctx, r.Repo, pr.BaseRef, rm.lastSHA, pr.HeadSHA); err == nil && ok {
				if !sameSnap && !strings.EqualFold(rm.lastState, "APPROVED") {
					trig, tErr := fetchReReview(rm.lastAt)
					if tErr != nil {
						return nil, &res.RateLimit, tErr
					}
					cached.reReview = trig
					rc.prCache[pr.Number] = cached
					pendingReReview = trig
				}
				if pendingReReview == nil {
					continue
				}
			}
		}
		ci, err := fg.GetCIStatus(ctx, r.Repo, pr.HeadSHA)
		if err != nil {
			return nil, &res.RateLimit, err
		}
		ciState := effectiveCIState(ci, d.CheckRunName, id)
		if ciState == model.CIPending {
			rc.ciPending[pr.Number] = true
			continue
		} else if delete(rc.ciPending, pr.Number); (ciState == model.CIFailed && ciGate) || fault {
			continue
		}
		if cached.retargeted {
			cached.retargeted = false
			rc.prCache[pr.Number] = cached
		}
		jobs = append(jobs, reviewJob{r, idx, pr, fg, pendingReReview})
	}
	return jobs, &res.RateLimit, nil
}
func (s *Scheduler) execJob(ctx context.Context, cfg model.Config, sc *secret.Scrubber, rtDir string, snap *model.StatusSnapshot, mu *sync.Mutex, sem chan struct{}, wg *sync.WaitGroup, job reviewJob) {
	defer func() { <-sem; wg.Done() }()
	to, _ := time.ParseDuration(cfg.Defaults.Timeout)
	to = cmp.Or(to, 900*time.Second)
	key := fmt.Sprintf("%s#%d", job.r.Repo, job.pr.Number)
	routes := config.EffectiveRoutes(cfg, job.r)
	initialModel := cmp.Or(job.r.Model, cfg.Defaults.Model)
	if len(routes) > 0 {
		initialModel = routes[0].EffectiveModel()
	}
	mu.Lock()
	snap.Active = append(snap.Active, model.ActiveReview{Repo: job.r.Repo, PR: job.pr.Number, SHA: job.pr.HeadSHA, Model: initialModel, StartedAt: s.now().UTC().Format(time.RFC3339), TimeoutS: int(to / time.Second)})
	_ = writeJSON(rtDir, "status.json", *snap)
	mu.Unlock()
	res, err := review.RunResult{}, error(nil)
	func() {
		defer func() {
			if r := recover(); r != nil {
				err = fmt.Errorf("worker panic: %v", r)
			}
		}()
		runCtx, cancel := context.WithTimeout(ctx, 4*to)
		defer cancel()
		if job.reReview != nil {
			_ = job.fg.AddCommentReaction(runCtx, job.r.Repo, job.reReview.CommentID, "eyes", job.reReview.IsReviewComment)
		}
		attempted := false
		for _, rt := range routes {
			rr := s.resolveRoute(cfg, rt)
			if s.routeBlocked(rtDir, rr, s.now()) {
				continue
			}
			attempted = true
			rtCopy := rt
			req := review.RunRequest{Repo: job.r.Repo, PR: job.pr.Number, ReReview: job.reReview != nil, Config: cfg, Store: s.opts.Store, Forge: job.fg, Route: &rtCopy}
			if s.opts.ReviewFunc != nil {
				res, err = s.opts.ReviewFunc(runCtx, req)
			} else {
				err = nil
				if tr, tAuth := cmp.Or(job.r.Tracker, cfg.Defaults.Tracker), cmp.Or(job.r.TrackerAuth, cfg.Defaults.TrackerAuth); tAuth != "" || tr == "github-issues" {
					if tAuth = cmp.Or(tAuth, cmp.Or(job.r.ForgeAuth, cfg.Defaults.ForgeAuth)); tAuth != "" {
						req.Tracker, err = trackerfactory.New(tr, cfg.Auth[tAuth], s.opts.Store, nil)
					}
				}
				if err == nil {
					if req.Harness, err = factory.New(rr.prof, s.opts.Store, ""); err == nil {
						res, err = review.Run(runCtx, req)
					}
				}
			}
			if err == nil {
				break
			}
			if errors.Is(err, model.ErrQuotaExhausted) {
				retryAfter := harness.DefaultQuotaCooldown
				var qe model.QuotaExhaustedError
				if errors.As(err, &qe) && qe.RetryAfter > 0 {
					retryAfter = qe.RetryAfter
				}
				_ = harness.LatchCooldown(rtDir, rr.hName, rr.cfg.HarnessAuth, rr.effMod, s.now().UTC().Add(retryAfter), err.Error(), sc)
				continue
			}
			if errors.Is(err, model.ErrAuthFault) {
				_ = harness.LatchAuthFault(rtDir, rr.cfg.HarnessAuth, rr.hName, rr.credKey, err.Error(), sc)
				if rr.cfg.HarnessAuth == "" {
					_ = harness.LatchFault(rtDir, rr.hName, rr.modID, rr.credKey, err.Error(), sc)
				}
				continue
			}
			if errors.Is(err, model.ErrModelInvalid) {
				_ = harness.LatchModelFault(rtDir, rr.hName, rr.modID, err.Error(), sc)
				continue
			}
			break
		}
		if !attempted && err == nil {
			err = fmt.Errorf("%w: all routes blocked", model.ErrQuotaExhausted)
		}
	}()
	mu.Lock()
	defer mu.Unlock()
	snap.Active = slices.DeleteFunc(snap.Active, func(a model.ActiveReview) bool { return a.Repo == job.r.Repo && a.PR == job.pr.Number })
	rr := model.RecentResult{SHA: job.pr.HeadSHA, Attempts: 1, At: s.now().UTC().Format(time.RFC3339), Result: cmp.Or(string(res.Verdict.Kind), "clean")}
	if prev := s.recentResults[key]; prev.SHA == job.pr.HeadSHA {
		rr.Attempts = prev.Attempts + 1
	}
	if err != nil {
		rr.Result, rr.Reason, rr.ErrorKind, rr.Retryable = "error", sc.Scrub(err.Error()), "review_failed", true
		if subErr := (*forge.SubmitError)(nil); errors.Is(err, review.ErrMalformedVerdict) {
			rr.Result, rr.ErrorKind, rr.Retryable = "malformed_verdict", "malformed_verdict", rr.Attempts < 2
		} else if errors.Is(err, model.ErrAuthFault) {
			rr.ErrorKind, rr.Retryable = "auth_fault", false
		} else if errors.Is(err, model.ErrModelInvalid) {
			rr.ErrorKind, rr.Retryable = "model_invalid", false
		} else if errors.Is(err, model.ErrQuotaExhausted) {
			rr.ErrorKind, rr.Retryable = "quota_exhausted", true
		} else if errors.As(err, &subErr) {
			if rr.ErrorKind, rr.Retryable = subErr.Kind, subErr.Retryable; subErr.HTTPStatus > 0 {
				rr.HTTPStatus = &subErr.HTTPStatus
			}
		} else if strings.HasPrefix(rr.Reason, "worker panic:") {
			rr.ErrorKind = "panic"
		}
		if job.reReview != nil && (rr.Retryable || rr.ErrorKind == "auth_fault" || rr.ErrorKind == "model_invalid") {
			if rc := s.repos[strings.ToLower(job.r.Repo)]; rc != nil {
				if ce, ok := rc.prCache[job.pr.Number]; ok && ce.sha == job.pr.HeadSHA && ce.reReview == nil {
					ce.reReview = job.reReview
					rc.prCache[job.pr.Number] = ce
				}
			}
		}
	}
	if s.recentResults[key] = rr; len(s.recentResults) > 500 {
		for k := range s.recentResults {
			delete(s.recentResults, k)
			break
		}
	}
	snap.RecentResults, snap.LastRepo, snap.LastPR, snap.Result, snap.FinishedAt = maps.Clone(s.recentResults), job.r.Repo, job.pr.Number, rr.Result, rr.At
	_ = writeJSON(rtDir, "status.json", *snap)
}
func pickB(p *bool, v bool) bool {
	if p != nil {
		return *p
	}
	return v
}
func nowUTC() string { return time.Now().UTC().Format(time.RFC3339) }
func classifyReviews(reviews []model.Review, login, headSHA string) reviewMatch {
	var out reviewMatch
	seenLatestAuto := false
	for i := len(reviews) - 1; i >= 0; i-- {
		rv := reviews[i]
		if !strings.EqualFold(rv.Author, login) || !prompt.IsAutomatedReview(rv.Body) {
			continue
		}
		if !seenLatestAuto {
			seenLatestAuto = true
			if strings.EqualFold(rv.State, "DISMISSED") {
				out.latestDismissed = true
			}
		}
		if strings.EqualFold(rv.State, "DISMISSED") {
			continue
		}
		sha := rv.CommitID
		if sha != "" && sha == headSHA {
			out.exactCount++
			if !out.exactMatch || rv.SubmittedAt.After(out.latestExactAt) {
				out.latestExactState = rv.State
				out.latestExactAt = rv.SubmittedAt
			}
			out.exactMatch = true
			out.lastSHA = sha
			out.lastState = out.latestExactState
			out.lastAt = out.latestExactAt
			continue
		}
		if sha != "" && (out.lastSHA == "" || rv.SubmittedAt.After(out.lastAt)) {
			out.lastSHA = sha
			out.lastState = rv.State
			out.lastAt = rv.SubmittedAt
		}
	}
	return out
}

func skipByTreeOrPatchID(ctx context.Context, fg forge.Forge, repo string, pr model.PullRequest, lastSHA string) bool {
	if lastSHA == "" || pr.HeadSHA == "" {
		return false
	}
	prevTree, err := fg.GetCommitTree(ctx, repo, lastSHA)
	if err != nil {
		return false
	}
	if prevTree != "" {
		if curTree, err := fg.GetCommitTree(ctx, repo, pr.HeadSHA); err == nil && curTree != "" && curTree == prevTree {
			return true
		}
	}
	prevDiff, err := fg.CompareDiff(ctx, repo, pr.BaseRef, lastSHA)
	if err != nil || strings.TrimSpace(prevDiff) == "" {
		return false
	}
	curDiff, err := fg.CompareDiff(ctx, repo, pr.BaseRef, pr.HeadSHA)
	if err != nil || strings.TrimSpace(curDiff) == "" {
		return false
	}
	prevPatchID, err := gitops.PatchID(ctx, prevDiff)
	if err != nil || prevPatchID == "" {
		return false
	}
	curPatchID, err := gitops.PatchID(ctx, curDiff)
	return err == nil && curPatchID != "" && curPatchID == prevPatchID
}
func tryLock(rtDir string, flags int) (io.Closer, error) {
	p := filepath.Join(rtDir, "daemon.lock")
	if err := checkReg(p); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(p, flags, 0o600)
	if err != nil {
		return nil, err
	}
	if err = flockTryEx(f.Fd()); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("daemon lock held: %w", err)
	}
	return daemonLock{f}, nil
}
func writeJSON(dir, name string, v any) error {
	b, err := json.Marshal(v)
	return cmp.Or(err, writeAtomic(dir, name, append(b, '\n')))
}
func writeAtomic(dir, name string, data []byte) error {
	target := filepath.Join(dir, name)
	if err := checkReg(target); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "."+name+".*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err = tmp.Write(data); err == nil {
		if err = cmp.Or(tmp.Chmod(0o600), tmp.Close()); err == nil {
			return os.Rename(tmp.Name(), target)
		}
	}
	_ = tmp.Close()
	return err
}
func checkReg(p string) error {
	if info, err := os.Lstat(p); err == nil && (info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular()) {
		return fmt.Errorf("%q must be a regular non-symlink file", filepath.Base(p))
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}
func readProcMemMB() (int, bool) {
	b, _ := os.ReadFile("/proc/meminfo")
	if _, s, ok := strings.Cut("\n"+string(b), "\nMemAvailable:"); ok {
		if line, _, _ := strings.Cut(s, "\n"); len(strings.Fields(line)) > 0 {
			kb, err := strconv.Atoi(strings.Fields(line)[0])
			return kb / 1024, err == nil && kb >= 0
		}
	}
	return 0, false
}

func (s *Scheduler) collectFaultsAndCooldowns(cfg model.Config, rtDir string, sc *secret.Scrubber, now time.Time) ([]model.HarnessFault, []model.RouteCooldown) {
	var targets []resolvedRoute
	seenT := map[string]bool{}
	for _, r := range cfg.Repos {
		if r.Paused {
			continue
		}
		for _, rt := range config.EffectiveRoutes(cfg, r) {
			rr := s.resolveRoute(cfg, rt)
			k := rr.hName + "|" + rr.cfg.HarnessAuth + "|" + rr.modID + "|" + rr.effMod + "|" + rr.credKey
			if rr.hName != "" && !seenT[k] {
				seenT[k], targets = true, append(targets, rr)
			}
		}
	}
	seenF, seenCD := map[string]bool{}, map[string]bool{}
	var faults []model.HarnessFault
	var cooldowns []model.RouteCooldown
	addF := func(kind string, f harness.Fault) {
		if k := kind + "|" + f.Harness + "|" + f.HarnessAuth + "|" + f.Model; !seenF[k] {
			seenF[k] = true
			faults = append(faults, model.HarnessFault{Kind: kind, Harness: f.Harness, HarnessAuth: f.HarnessAuth, Model: f.Model, Reason: sc.Scrub(f.Reason), LatchedAt: f.LatchedAt.UTC().Format(time.RFC3339)})
		}
	}
	addCD := func(cd harness.Cooldown) {
		if k := cd.Harness + "|" + cd.HarnessAuth + "|" + cd.Model; !seenCD[k] {
			seenCD[k] = true
			cooldowns = append(cooldowns, model.RouteCooldown{Harness: cd.Harness, HarnessAuth: cd.HarnessAuth, Model: cd.Model, Reason: sc.Scrub(cd.Reason), Until: cd.Until.UTC().Format(time.RFC3339)})
		}
	}
	for _, t := range targets {
		if f, ok, err := harness.ActiveAuthFault(rtDir, t.cfg.HarnessAuth, t.hName, t.credKey); err == nil && ok {
			addF(cmp.Or(f.Kind, harness.FaultKindAuth), f)
		}
		if f, ok, err := harness.ActiveFault(rtDir, t.hName, t.modID, t.credKey); err == nil && ok {
			addF(cmp.Or(f.Kind, harness.FaultKindAuth), f)
		}
		if f, ok, err := harness.ActiveModelFault(rtDir, t.hName, t.modID); err == nil && ok {
			addF(cmp.Or(f.Kind, harness.FaultKindModelInvalid), f)
		}
		if cd, ok, err := harness.ActiveCooldown(rtDir, t.cfg.HarnessAuth, t.hName, t.effMod, now); err == nil && ok {
			addCD(cd)
		} else if t.modID != t.effMod {
			if cd, ok, err := harness.ActiveCooldown(rtDir, t.cfg.HarnessAuth, t.hName, t.modID, now); err == nil && ok {
				addCD(cd)
			}
		}
	}
	slices.SortFunc(faults, func(a, b model.HarnessFault) int {
		return cmp.Or(cmp.Compare(a.Kind, b.Kind), cmp.Compare(a.Harness, b.Harness), cmp.Compare(a.HarnessAuth, b.HarnessAuth), cmp.Compare(a.Model, b.Model))
	})
	slices.SortFunc(cooldowns, func(a, b model.RouteCooldown) int {
		return cmp.Or(cmp.Compare(a.Harness, b.Harness), cmp.Compare(a.HarnessAuth, b.HarnessAuth), cmp.Compare(a.Model, b.Model))
	})
	return faults, cooldowns
}
