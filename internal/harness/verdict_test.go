package harness_test

import (
	"testing"

	"github.com/hanzhad/pr-auto-review/internal/harness"
	"github.com/hanzhad/pr-auto-review/internal/model"
)

func TestParseVerdictNonBlocking(t *testing.T) {
	cases := []struct {
		name            string
		input           string
		wantKind        model.VerdictKind
		wantFindings    int
		wantNonBlocking bool
	}{
		{
			name:            "single_non_blocking_finding",
			input:           "**1 non-blocking finding.** — PR description omits test note.",
			wantKind:        model.VerdictFindings,
			wantFindings:    1,
			wantNonBlocking: true,
		},
		{
			name:            "multiple_non_blocking_findings",
			input:           "\n\n**3 non-blocking findings.** — PR body items only.\n\n1. Clarify scope.",
			wantKind:        model.VerdictFindings,
			wantFindings:    3,
			wantNonBlocking: true,
		},
		{
			name:            "single_blocking_finding",
			input:           "**1 finding.** — nil pointer dereference.",
			wantKind:        model.VerdictFindings,
			wantFindings:    1,
			wantNonBlocking: false,
		},
		{
			name:            "zero_non_blocking_findings_malformed",
			input:           "**0 non-blocking findings.**",
			wantKind:        model.VerdictMalformed,
			wantFindings:    0,
			wantNonBlocking: false,
		},
		{
			name:            "malformed_non_blocking_count",
			input:           "**2abc non-blocking findings.**",
			wantKind:        model.VerdictMalformed,
			wantFindings:    0,
			wantNonBlocking: false,
		},
		{
			name:            "clean_verdict",
			input:           "**No findings.** — looks good.",
			wantKind:        model.VerdictClean,
			wantFindings:    0,
			wantNonBlocking: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := harness.ParseVerdict(tc.input)
			if got.Kind != tc.wantKind || got.Findings != tc.wantFindings || got.NonBlocking != tc.wantNonBlocking {
				t.Fatalf("ParseVerdict(%q) = %+v, want kind=%q findings=%d non_blocking=%v",
					tc.input, got, tc.wantKind, tc.wantFindings, tc.wantNonBlocking)
			}
		})
	}
}
