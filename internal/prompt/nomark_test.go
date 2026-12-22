package prompt_test

import (
	"strings"
	"testing"

	"github.com/hanzhad/pr-auto-review/internal/prompt"
)

func TestFormatReviewNoMachineMark(t *testing.T) {
	const sha = "0123456789abcdef0123456789abcdef01234567"

	cases := []struct {
		name     string
		body     string
		sha      string
		wantText string
	}{
		{
			name:     "clean_with_full_sha",
			body:     "**No findings.** — clean change.\n\n",
			sha:      sha,
			wantText: "**No findings.** — clean change.\n\n---\n_Automated review._ • Commit: 0123456\n",
		},
		{
			name:     "findings_with_full_sha",
			body:     "**2 findings.** — issues found.\n\n1. Fix nil check.",
			sha:      sha,
			wantText: "**2 findings.** — issues found.\n\n1. Fix nil check.\n\n---\n_Automated review._ • Commit: 0123456\n",
		},
		{
			name:     "empty_body_with_sha",
			body:     "",
			sha:      sha,
			wantText: "---\n_Automated review._ • Commit: 0123456\n",
		},
		{
			name:     "body_with_empty_sha",
			body:     "**No findings.**",
			sha:      "",
			wantText: "**No findings.**\n\n---\n_Automated review._\n",
		},
		{
			name:     "body_with_short_sha",
			body:     "**No findings.**",
			sha:      "abc12",
			wantText: "**No findings.**\n\n---\n_Automated review._ • Commit: abc12\n",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := prompt.FormatReview(tc.body, tc.sha)
			if got != tc.wantText {
				t.Fatalf("FormatReview(%q, %q) =\n%q\nwant:\n%q", tc.body, tc.sha, got, tc.wantText)
			}
			if strings.Contains(got, "<!-- auto-review:") || strings.Contains(got, "<!--") {
				t.Fatalf("FormatReview must not embed hidden HTML comment marks:\n%s", got)
			}
			if !strings.Contains(got, "_Automated review._") {
				t.Fatalf("FormatReview missing visible footer:\n%s", got)
			}
			if tc.sha != "" {
				wantShort := tc.sha
				if len(wantShort) > 7 {
					wantShort = wantShort[:7]
				}
				if !strings.Contains(got, wantShort) {
					t.Fatalf("FormatReview missing short SHA %q:\n%s", wantShort, got)
				}
			}
			if !prompt.IsAutomatedReview(got) {
				t.Fatalf("IsAutomatedReview(FormatReview(...)) = false, want true")
			}
		})
	}
}

func TestIsAutomatedReviewNoMarkFooters(t *testing.T) {
	const sha = "0123456789abcdef0123456789abcdef01234567"

	cases := []struct {
		name string
		text string
		want bool
	}{
		{
			name: "formatted_v2_review",
			text: prompt.FormatReview("**No findings.**", sha),
			want: true,
		},
		{
			name: "v2_footer_without_sha",
			text: "**No findings.**\n\n---\n_Automated review._\n",
			want: true,
		},
		{
			name: "legacy_v1_exact",
			text: "Automated review. Not an approval.",
			want: true,
		},
		{
			name: "legacy_v1_footer",
			text: "Looks good.\n\n---\n_Automated review. Not an approval._ • Commit: 0123456\n",
			want: true,
		},
		{
			name: "manual_human_lgtm",
			text: "LGTM! Ship it.",
			want: false,
		},
		{
			name: "manual_human_feedback",
			text: "Please add a unit test for the edge case on line 42.",
			want: false,
		},
		{
			name: "ci_bot_comment",
			text: "ci/check: passed on commit 0123456",
			want: false,
		},
		{
			name: "empty_body",
			text: "",
			want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := prompt.IsAutomatedReview(tc.text); got != tc.want {
				t.Errorf("IsAutomatedReview(%q) = %v, want %v", tc.text, got, tc.want)
			}
		})
	}
}
