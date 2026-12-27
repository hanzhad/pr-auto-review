package scheduler

import (
	"cmp"
	"regexp"
	"strings"
	"time"

	"github.com/hanzhad/pr-auto-review/internal/model"
	"github.com/hanzhad/pr-auto-review/internal/prompt"
)

const maxReReviewsPerSHA = 2

var reReviewSlashPattern = regexp.MustCompile(`(?i)(?:^|[\s(\[,;:])/re-review(?:$|[\s.,!?;:\])])`)

type reReviewTrigger struct {
	CommentID       int64
	IsReviewComment bool
	CreatedAt       time.Time
}

func isTrustedReReviewer(assoc string) bool {
	switch strings.ToUpper(strings.TrimSpace(assoc)) {
	case "OWNER", "MEMBER", "COLLABORATOR":
		return true
	default:
		return false
	}
}

func hasReReviewCommand(body string, id model.Identity) bool {
	if strings.TrimSpace(body) == "" {
		return false
	}
	var mentionPattern *regexp.Regexp
	if id.IsApp && strings.TrimSpace(id.AppSlug) != "" {
		slug := regexp.QuoteMeta(strings.TrimSpace(id.AppSlug))
		mentionPattern = regexp.MustCompile(`(?i)(?:^|[\s(\[,;:])@` + slug + `\s+/?re-review(?:$|[\s.,!?;:\])])`)
	}
	var fenceChar byte
	fenceLen := 0
	for _, rawLine := range strings.Split(body, "\n") {
		line := strings.TrimSuffix(rawLine, "\r")
		trimmed := strings.TrimLeft(line, " \t")
		if fenceLen > 0 {
			if n := countLeadingByte(trimmed, fenceChar); n >= fenceLen && strings.TrimSpace(trimmed[n:]) == "" {
				fenceChar, fenceLen = 0, 0
			}
			continue
		}
		if len(trimmed) >= 3 && (trimmed[0] == '`' || trimmed[0] == '~') {
			if n := countLeadingByte(trimmed, trimmed[0]); n >= 3 {
				fenceChar, fenceLen = trimmed[0], n
				continue
			}
		}
		if strings.HasPrefix(trimmed, ">") {
			continue
		}
		if reReviewSlashPattern.MatchString(line) {
			return true
		}
		if mentionPattern != nil && mentionPattern.MatchString(line) {
			return true
		}
	}
	return false
}

func countLeadingByte(s string, b byte) int {
	n := 0
	for n < len(s) && s[n] == b {
		n++
	}
	return n
}

func findReReviewTrigger(reviewComments, issueComments []model.Comment, latestExactAt time.Time, id model.Identity) *reReviewTrigger {
	var best *reReviewTrigger
	consider := func(comments []model.Comment, isReview bool) {
		for _, c := range comments {
			if !c.CreatedAt.After(latestExactAt) {
				continue
			}
			if !isTrustedReReviewer(c.AuthorAssociation) {
				continue
			}
			if prompt.IsAutomatedReview(c.Body) {
				continue
			}
			if !hasReReviewCommand(c.Body, id) {
				continue
			}
			if best == nil || c.CreatedAt.After(best.CreatedAt) || (c.CreatedAt.Equal(best.CreatedAt) && c.ID > best.CommentID) {
				best = &reReviewTrigger{
					CommentID:       c.ID,
					IsReviewComment: isReview,
					CreatedAt:       c.CreatedAt,
				}
			}
		}
	}
	consider(reviewComments, true)
	consider(issueComments, false)
	return best
}

func effectiveCIState(ci model.CIStatus, checkRunName string, id model.Identity) model.CIState {
	if len(ci.Items) == 0 {
		return ci.State
	}
	ignoredAny := false
	var pending, failed bool
	for _, item := range ci.Items {
		if isOwnCheckRun(item, checkRunName, id) {
			ignoredAny = true
			continue
		}
		if item.Kind == "commit_status" {
			pending = pending || item.Status == "pending"
			failed = failed || item.Status == "failure" || item.Status == "error"
		} else {
			pending = pending || item.Status != "completed"
			failed = failed || (item.Status == "completed" && isFailedCIConclusion(item.Conclusion))
		}
	}
	if !ignoredAny {
		return ci.State
	}
	if pending {
		return model.CIPending
	}
	if failed {
		return model.CIFailed
	}
	return model.CISettled
}

func isOwnCheckRun(item model.CICheckItem, checkRunName string, id model.Identity) bool {
	ownName := cmp.Or(strings.TrimSpace(checkRunName), "auto-review")
	if !strings.EqualFold(strings.TrimSpace(item.Name), ownName) {
		return false
	}
	switch item.Kind {
	case "check_run":
		if item.AppSlug != "" {
			return id.AppSlug != "" && strings.EqualFold(item.AppSlug, id.AppSlug)
		}
		return true
	case "":
		return item.AppSlug == ""
	default:
		return false
	}
}

func isFailedCIConclusion(c string) bool {
	return c == "failure" || c == "timed_out" || c == "cancelled" || c == "action_required" || c == "startup_failure"
}
