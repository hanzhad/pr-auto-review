package trackertest

import (
	"cmp"
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"github.com/hanzhad/pr-auto-review/internal/model"
	"github.com/hanzhad/pr-auto-review/internal/secret"
	"github.com/hanzhad/pr-auto-review/internal/tracker"
)

const fakeMaxFetched = 3

var (
	fakeClosingRE = regexp.MustCompile(`(?i)\b(?:closes|close|closed|fixes|fix|fixed|resolves|resolve|resolved)\s*:?\s*(?:([A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+)#([0-9]+)|#([0-9]+))\b`)
	fakeRelatedRE = regexp.MustCompile(`(?i)\b(?:part\s+of|refs|ref)\s*:?\s*(?:([A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+)#([0-9]+)|#([0-9]+))\b`)
	fakeHeadNumRE = regexp.MustCompile(`(?i)(?:^|/|[-_](?:issue|gh)-?|#)([0-9]+)(?:-|_|/|$)`)
	fakeLinearRE  = regexp.MustCompile(`\b([A-Z][A-Z0-9]{1,9}-\d+)\b`)
)

// FakeIssue represents an in-memory issue record served by FakeTracker.
type FakeIssue struct {
	Title, State, Body string
	Unreadable         bool
}

// FakeTracker is an in-memory contract-verified tracker.Tracker fake.
type FakeTracker struct {
	mu                                    sync.Mutex
	TrackerName                           string
	Issues                                map[string]FakeIssue
	Secrets                               []string
	Err, HealthErr                        error
	MissingSecret                         bool
	ResolveCalls, HealthCalls, FetchCalls int
	Requests                              []tracker.TrackerRequest
}

func (f *FakeTracker) Name() string { return cmp.Or(f.TrackerName, "fake-tracker") }

func (f *FakeTracker) SetFault(err, healthErr error) {
	f.mu.Lock()
	f.Err, f.HealthErr = err, healthErr
	f.mu.Unlock()
}

func (f *FakeTracker) Calls() (resolve, health, fetch int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.ResolveCalls, f.HealthCalls, f.FetchCalls
}

func (f *FakeTracker) Health(_ context.Context) error {
	f.mu.Lock()
	f.HealthCalls++
	missing, hErr, secs := f.MissingSecret, cmp.Or(f.HealthErr, f.Err), append([]string(nil), f.Secrets...)
	f.mu.Unlock()
	if missing {
		return scrubFakeErr(fmt.Errorf("%w: missing tracker secret", model.ErrSecretNotFound), secs)
	}
	return scrubFakeErr(hErr, secs)
}

func (f *FakeTracker) ResolveIssues(_ context.Context, req tracker.TrackerRequest) (tracker.TaskBriefing, error) {
	f.mu.Lock()
	f.ResolveCalls++
	f.Requests = append(f.Requests, req)
	missing, rErr, secs, issues := f.MissingSecret, f.Err, append([]string(nil), f.Secrets...), f.Issues
	f.mu.Unlock()
	if missing {
		return tracker.TaskBriefing{}, scrubFakeErr(fmt.Errorf("%w: missing tracker secret", model.ErrSecretNotFound), secs)
	}
	if rErr != nil {
		return tracker.TaskBriefing{}, scrubFakeErr(rErr, secs)
	}
	keys := extractFakeRefs(req)
	if len(keys) == 0 {
		return tracker.TaskBriefing{}, nil
	}
	var out tracker.TaskBriefing
	var sections []string
	for i, key := range keys {
		if out.Fetched >= fakeMaxFetched {
			out.Additional = append(out.Additional, keys[i:]...)
			break
		}
		f.mu.Lock()
		f.FetchCalls++
		f.mu.Unlock()
		issue, ok := lookupFakeIssue(issues, req.Repo, key)
		if !ok || issue.Unreadable {
			out.Unreadable = append(out.Unreadable, key)
			continue
		}
		out.Fetched++
		sections = append(sections, strings.TrimSpace(fmt.Sprintf("### %s: %s (%s)\n%s",
			key, strings.TrimSpace(issue.Title), cmp.Or(issue.State, "open"), strings.TrimSpace(issue.Body))))
	}
	if len(out.Unreadable) > 0 {
		sections = append(sections, "Unreadable issues: "+strings.Join(out.Unreadable, ", "))
	}
	if len(out.Additional) > 0 {
		sections = append(sections, "Additional issues: "+strings.Join(out.Additional, ", "))
	}
	out.Markdown = scrubFakeText(strings.Join(sections, "\n\n"), secs)
	return out, nil
}

func extractFakeRefs(req tracker.TrackerRequest) []string {
	type cand struct {
		key     string
		closing bool
	}
	var all []cand
	byNorm := map[string]int{}
	add := func(key string, closing bool) {
		if key == "" {
			return
		}
		if idx, ok := byNorm[strings.ToLower(key)]; ok {
			if closing {
				all[idx].closing = true
			}
			return
		}
		byNorm[strings.ToLower(key)] = len(all)
		all = append(all, cand{key: key, closing: closing})
	}
	addGH := func(refRepo, numStr string, closing bool) {
		if n, err := strconv.Atoi(numStr); err == nil && n > 0 {
			if refRepo != "" && !strings.EqualFold(refRepo, req.Repo) {
				add(fmt.Sprintf("%s#%d", refRepo, n), closing)
				return
			}
			add(fmt.Sprintf("#%d", n), closing)
		}
	}
	for _, m := range fakeClosingRE.FindAllStringSubmatch(req.Body, -1) {
		addGH(m[1], cmp.Or(m[2], m[3]), true)
	}
	for _, input := range []string{req.Title, req.Body, req.HeadRef} {
		for _, m := range fakeLinearRE.FindAllStringSubmatch(input, -1) {
			add(m[1], true)
		}
	}
	for _, m := range fakeHeadNumRE.FindAllStringSubmatch(req.HeadRef, -1) {
		addGH("", m[1], false)
	}
	for _, m := range fakeRelatedRE.FindAllStringSubmatch(req.Body, -1) {
		addGH(m[1], cmp.Or(m[2], m[3]), false)
	}
	var ordered []string
	for _, pass := range []bool{true, false} {
		for _, c := range all {
			if c.closing == pass {
				ordered = append(ordered, c.key)
			}
		}
	}
	return ordered
}

func lookupFakeIssue(issues map[string]FakeIssue, repo, key string) (FakeIssue, bool) {
	if iss, ok := issues[key]; ok {
		return iss, true
	}
	if strings.HasPrefix(key, "#") && repo != "" {
		if iss, ok := issues[repo+key]; ok {
			return iss, true
		}
	}
	return FakeIssue{}, false
}

func scrubFakeText(text string, secrets []string) string {
	sc := secret.NewScrubber()
	for _, s := range secrets {
		if s != "" {
			sc.Add([]byte(s))
		}
	}
	return sc.Scrub(text)
}

func scrubFakeErr(err error, secrets []string) error {
	if err == nil {
		return nil
	}
	msg := scrubFakeText(err.Error(), secrets)
	if strings.Contains(err.Error(), model.ErrSecretNotFound.Error()) {
		return fmt.Errorf("%w: %s", model.ErrSecretNotFound, msg)
	}
	return fmt.Errorf("%s", msg)
}
