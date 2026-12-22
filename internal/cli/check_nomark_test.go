package cli_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hanzhad/pr-auto-review/internal/cli"
	"github.com/hanzhad/pr-auto-review/internal/daemon"
	"github.com/hanzhad/pr-auto-review/internal/forge"
	"github.com/hanzhad/pr-auto-review/internal/forge/forgetest"
	"github.com/hanzhad/pr-auto-review/internal/model"
	"github.com/hanzhad/pr-auto-review/internal/review"
	"github.com/hanzhad/pr-auto-review/internal/secret"
)

type nomarkCheckPayload struct {
	OK          bool   `json:"ok"`
	Repo        string `json:"repo"`
	PR          int    `json:"pr"`
	HeadSHA     string `json:"head_sha"`
	Reviewed    bool   `json:"reviewed"`
	Verdict     string `json:"verdict"`
	Findings    int    `json:"findings"`
	NonBlocking bool   `json:"non_blocking"`
	Stale       bool   `json:"stale"`
	ReviewSHA   string `json:"review_sha"`
	Error       string `json:"error"`
}

type nomarkCheckCase struct {
	name            string
	reviews         func(login string) []model.Review
	wantCode        int
	wantReviewed    bool
	wantVerdict     string
	wantFindings    int
	wantNonBlocking bool
	wantStale       bool
	wantReviewSHA   string
}

func nomarkBody(header, sha string) string {
	short := sha
	if len(short) > 7 {
		short = short[:7]
	}
	return header + "\n\n---\n_Automated review._ • Commit: " + short + "\n"
}

func nomarkCheckCases(headSHA, oldSHA string) []nomarkCheckCase {
	return []nomarkCheckCase{
		{
			name: "clean_approved",
			reviews: func(login string) []model.Review {
				return []model.Review{{
					ID: 1, Author: login, CommitID: headSHA, State: "APPROVED",
					Body: nomarkBody("**No findings.** — clean change.", headSHA),
				}}
			},
			wantCode: 0, wantReviewed: true, wantVerdict: "clean", wantFindings: 0, wantNonBlocking: false, wantReviewSHA: headSHA,
		},
		{
			name: "clean_commented_self_pr",
			reviews: func(login string) []model.Review {
				return []model.Review{{
					ID: 2, Author: login, CommitID: headSHA, State: "COMMENTED",
					Body: nomarkBody("**No findings.** — self-PR clean.", headSHA),
				}}
			},
			wantCode: 0, wantReviewed: true, wantVerdict: "clean", wantFindings: 0, wantNonBlocking: false, wantReviewSHA: headSHA,
		},
		{
			name: "findings_changes_requested",
			reviews: func(login string) []model.Review {
				return []model.Review{{
					ID: 3, Author: login, CommitID: headSHA, State: "CHANGES_REQUESTED",
					Body: nomarkBody("**2 findings.** — fix issues.\n\n1. Bug A.\n2. Bug B.", headSHA),
				}}
			},
			wantCode: 3, wantReviewed: true, wantVerdict: "findings", wantFindings: 2, wantNonBlocking: false, wantReviewSHA: headSHA,
		},
		{
			name: "findings_commented_self_pr",
			reviews: func(login string) []model.Review {
				return []model.Review{{
					ID: 4, Author: login, CommitID: headSHA, State: "COMMENTED",
					Body: nomarkBody("**2 findings.** — fix issues.\n\n1. Bug A.\n2. Bug B.", headSHA),
				}}
			},
			wantCode: 3, wantReviewed: true, wantVerdict: "findings", wantFindings: 2, wantNonBlocking: false, wantReviewSHA: headSHA,
		},
		{
			name: "non_blocking_finding_commented",
			reviews: func(login string) []model.Review {
				return []model.Review{{
					ID: 5, Author: login, CommitID: headSHA, State: "COMMENTED",
					Body: nomarkBody("**1 non-blocking finding.** — PR description note.\n\n1. Add test command.", headSHA),
				}}
			},
			wantCode: 0, wantReviewed: true, wantVerdict: "findings", wantFindings: 1, wantNonBlocking: true, wantReviewSHA: headSHA,
		},
		{
			name: "legacy_v1_footer_changes_requested",
			reviews: func(login string) []model.Review {
				return []model.Review{{
					ID: 6, Author: login, CommitID: headSHA, State: "CHANGES_REQUESTED",
					Body: "Found issues in handler.\n\nAutomated review. Not an approval.",
				}}
			},
			wantCode: 3, wantReviewed: true, wantVerdict: "findings", wantFindings: 0, wantNonBlocking: false, wantReviewSHA: headSHA,
		},
		{
			name: "legacy_v1_footer_approved",
			reviews: func(login string) []model.Review {
				return []model.Review{{
					ID: 7, Author: login, CommitID: headSHA, State: "APPROVED",
					Body: "Looks good.\n\nAutomated review. Not an approval.",
				}}
			},
			wantCode: 0, wantReviewed: true, wantVerdict: "clean", wantFindings: 0, wantNonBlocking: false, wantReviewSHA: headSHA,
		},
		{
			name: "legacy_v1_footer_commented",
			reviews: func(login string) []model.Review {
				return []model.Review{{
					ID: 8, Author: login, CommitID: headSHA, State: "COMMENTED",
					Body: "Looks good.\n\nAutomated review. Not an approval.",
				}}
			},
			wantCode: 0, wantReviewed: true, wantVerdict: "clean", wantFindings: 0, wantNonBlocking: false, wantReviewSHA: headSHA,
		},
		{
			name: "pending_no_reviews",
			reviews: func(string) []model.Review {
				return nil
			},
			wantCode: 4, wantReviewed: false, wantVerdict: "", wantFindings: 0, wantNonBlocking: false, wantStale: false, wantReviewSHA: "",
		},
		{
			name: "pending_manual_comment_without_footer",
			reviews: func(login string) []model.Review {
				return []model.Review{{
					ID: 9, Author: login, CommitID: headSHA, State: "APPROVED",
					Body: "LGTM! Manual review.",
				}}
			},
			wantCode: 4, wantReviewed: false, wantVerdict: "", wantFindings: 0, wantNonBlocking: false, wantStale: false, wantReviewSHA: "",
		},
		{
			name: "pending_dismissed_review",
			reviews: func(login string) []model.Review {
				return []model.Review{{
					ID: 10, Author: login, CommitID: headSHA, State: "DISMISSED",
					Body: nomarkBody("**No findings.**", headSHA),
				}}
			},
			wantCode: 4, wantReviewed: false, wantVerdict: "", wantFindings: 0, wantNonBlocking: false, wantStale: false, wantReviewSHA: "",
		},
		{
			name: "pending_stale_review_on_old_sha",
			reviews: func(login string) []model.Review {
				return []model.Review{{
					ID: 11, Author: login, CommitID: oldSHA, State: "APPROVED",
					Body: nomarkBody("**No findings.**", oldSHA),
				}}
			},
			wantCode: 4, wantReviewed: false, wantVerdict: "", wantFindings: 0, wantNonBlocking: false, wantStale: true, wantReviewSHA: oldSHA,
		},
	}
}

func assertNoMarkCheckPayload(t *testing.T, tc nomarkCheckCase, headSHA string, p nomarkCheckPayload) {
	t.Helper()
	if !p.OK || p.Repo != "acme/api" || p.PR != 7 || p.HeadSHA != headSHA ||
		p.Reviewed != tc.wantReviewed || p.Verdict != tc.wantVerdict ||
		p.Findings != tc.wantFindings || p.NonBlocking != tc.wantNonBlocking ||
		p.Stale != tc.wantStale || p.ReviewSHA != tc.wantReviewSHA {
		t.Fatalf("unexpected payload:\ngot:  %+v\nwant: reviewed=%v verdict=%q findings=%d non_blocking=%v stale=%v review_sha=%q",
			p, tc.wantReviewed, tc.wantVerdict, tc.wantFindings, tc.wantNonBlocking, tc.wantStale, tc.wantReviewSHA)
	}
}

func nomarkWritePEM(t *testing.T, path string) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa.GenerateKey: %v", err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatalf("MarshalPKCS8PrivateKey: %v", err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE " + "KEY", Bytes: der})
	if err := os.WriteFile(path, pemBytes, 0o600); err != nil {
		t.Fatalf("write pem: %v", err)
	}
}

func TestCheckCLIAndDaemonRPCNoMachineMark(t *testing.T) {
	const (
		headSHA = "1111111111111111111111111111111111111111"
		oldSHA  = "0000000000000000000000000000000000000000"
	)
	cases := nomarkCheckCases(headSHA, oldSHA)

	t.Run("cli_standalone_github_pat", func(t *testing.T) {
		tok := "gh" + "p_" + strings.Repeat("NoMarkPat1", 4)
		envName := "AUTO_REVIEW_NOMARK_PAT"
		t.Setenv(envName, tok)

		var mu sync.Mutex
		var current []model.Review
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer "+tok {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/user":
				_, _ = w.Write([]byte(`{"login":"alice","type":"User"}`))
			case "/repos/acme/api/pulls/7":
				_, _ = w.Write([]byte(fmt.Sprintf(`{"number":7,"title":"PR","body":"","draft":false,"updated_at":"2026-03-01T12:00:00Z","user":{"login":"alice"},"head":{"sha":%q,"ref":"feat/x"},"base":{"ref":"main"},"labels":[],"assignees":[]}`, headSHA)))
			case "/repos/acme/api/pulls/7/reviews":
				mu.Lock()
				revs := append([]model.Review(nil), current...)
				mu.Unlock()
				type wire struct {
					ID   int64 `json:"id"`
					User struct {
						Login string `json:"login"`
					} `json:"user"`
					CommitID    string `json:"commit_id"`
					State       string `json:"state"`
					Body        string `json:"body"`
					SubmittedAt string `json:"submitted_at"`
				}
				out := make([]wire, 0, len(revs))
				for _, rv := range revs {
					w := wire{ID: rv.ID, CommitID: rv.CommitID, State: rv.State, Body: rv.Body, SubmittedAt: "2026-03-01T12:05:00Z"}
					w.User.Login = rv.Author
					out = append(out, w)
				}
				_ = json.NewEncoder(w).Encode(out)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		dir := t.TempDir()
		cfgPath := filepath.Join(dir, "config.yaml")
		cfgYAML := fmt.Sprintf(`version: 2
secrets:
  mode: ram
  runtime_dir: %q
  vps:
    env:
      gh-pat: %s
auth:
  pat:
    kind: github-pat
    token_secret: gh-pat
    base_url: %q
defaults:
  forge: github
  forge_auth: pat
repos:
  - repo: acme/api
`, filepath.Join(dir, "rt"), envName, srv.URL)
		if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o600); err != nil {
			t.Fatalf("write config: %v", err)
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				mu.Lock()
				current = tc.reviews("alice")
				mu.Unlock()

				var stdout, stderr bytes.Buffer
				code := cli.RunCheck([]string{"acme/api", "7", "--vps-secrets", "--config", cfgPath, "--json"}, &stdout, &stderr)
				if code != tc.wantCode {
					t.Fatalf("exit = %d, want %d (stdout=%q stderr=%q)", code, tc.wantCode, stdout.String(), stderr.String())
				}
				var p nomarkCheckPayload
				if err := json.Unmarshal(stdout.Bytes(), &p); err != nil {
					t.Fatalf("invalid JSON %q: %v", stdout.String(), err)
				}
				assertNoMarkCheckPayload(t, tc, headSHA, p)
			})
		}
	})

	t.Run("cli_standalone_github_app", func(t *testing.T) {
		dir := t.TempDir()
		pemPath := filepath.Join(dir, "app.pem")
		nomarkWritePEM(t, pemPath)
		instTok := "inst-tok-" + strings.Repeat("NoMarkApp", 3)

		var mu sync.Mutex
		var current []model.Review
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/app":
				_, _ = w.Write([]byte(`{"id":42,"slug":"review-app"}`))
			case r.Method == http.MethodPost && r.URL.Path == "/app/installations/84/access_tokens":
				w.WriteHeader(http.StatusCreated)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"token":      instTok,
					"expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
				})
			case r.URL.Path == "/repos/acme/api/pulls/7":
				if r.Header.Get("Authorization") != "Bearer "+instTok {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				_, _ = w.Write([]byte(fmt.Sprintf(`{"number":7,"title":"PR","body":"","draft":false,"updated_at":"2026-03-01T12:00:00Z","user":{"login":"bob"},"head":{"sha":%q,"ref":"feat/x"},"base":{"ref":"main"},"labels":[],"assignees":[]}`, headSHA)))
			case r.URL.Path == "/repos/acme/api/pulls/7/reviews":
				if r.Header.Get("Authorization") != "Bearer "+instTok {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				mu.Lock()
				revs := append([]model.Review(nil), current...)
				mu.Unlock()
				type wire struct {
					ID   int64 `json:"id"`
					User struct {
						Login string `json:"login"`
					} `json:"user"`
					CommitID    string `json:"commit_id"`
					State       string `json:"state"`
					Body        string `json:"body"`
					SubmittedAt string `json:"submitted_at"`
				}
				out := make([]wire, 0, len(revs))
				for _, rv := range revs {
					w := wire{ID: rv.ID, CommitID: rv.CommitID, State: rv.State, Body: rv.Body, SubmittedAt: "2026-03-01T12:05:00Z"}
					w.User.Login = rv.Author
					out = append(out, w)
				}
				_ = json.NewEncoder(w).Encode(out)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		cfgPath := filepath.Join(dir, "config.yaml")
		cfgYAML := fmt.Sprintf(`version: 2
secrets:
  mode: ram
  runtime_dir: %q
  vps:
    files:
      app-key: %q
auth:
  app:
    kind: github-app
    app_id: 42
    installation_id: 84
    private_key_secret: app-key
    base_url: %q
defaults:
  forge: github
  forge_auth: app
repos:
  - repo: acme/api
`, filepath.Join(dir, "rt"), pemPath, srv.URL)
		if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o600); err != nil {
			t.Fatalf("write config: %v", err)
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				mu.Lock()
				current = tc.reviews("review-app[bot]")
				mu.Unlock()

				var stdout, stderr bytes.Buffer
				code := cli.RunCheck([]string{"acme/api", "7", "--vps-secrets", "--config", cfgPath, "--json"}, &stdout, &stderr)
				if code != tc.wantCode {
					t.Fatalf("exit = %d, want %d (stdout=%q stderr=%q)", code, tc.wantCode, stdout.String(), stderr.String())
				}
				var p nomarkCheckPayload
				if err := json.Unmarshal(stdout.Bytes(), &p); err != nil {
					t.Fatalf("invalid JSON %q: %v", stdout.String(), err)
				}
				assertNoMarkCheckPayload(t, tc, headSHA, p)
			})
		}
	})

	daemonIdentities := []struct {
		name string
		id   model.Identity
	}{
		{name: "daemon_rpc_github_app", id: model.Identity{Login: "review-app[bot]", AppSlug: "review-app", IsApp: true}},
		{name: "daemon_rpc_github_pat", id: model.Identity{Login: "alice", IsApp: false}},
	}

	for _, mode := range daemonIdentities {
		t.Run(mode.name, func(t *testing.T) {
			base, err := os.MkdirTemp("/tmp", "ar-nm-*")
			if err != nil {
				t.Fatalf("MkdirTemp: %v", err)
			}
			t.Cleanup(func() { _ = os.RemoveAll(base) })

			rtDir := filepath.Join(base, "rt")
			cfgPath := filepath.Join(base, "config.yaml")
			cfgYAML := fmt.Sprintf(`version: 2
interval: "1h"
secrets:
  mode: ram
  runtime_dir: %q
auth:
  pat:
    kind: github-pat
    token_secret: gh-pat
defaults:
  forge: github
  forge_auth: pat
repos:
  - repo: acme/api
`, rtDir)
			if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o600); err != nil {
				t.Fatalf("write config: %v", err)
			}

			fg := forgetest.NewFakeForge(mode.id)
			fg.DefaultCI = model.CISettled
			fg.PR = model.PullRequest{
				Number: 7, Title: "Daemon check PR", Author: "bob", HeadSHA: headSHA, HeadRef: "feat/x", BaseRef: "main",
			}

			evCh := make(chan daemon.Event, 16)
			d, err := daemon.New(daemon.Options{
				ConfigPath:     cfgPath,
				ConfigExplicit: true,
				RuntimeDir:     rtDir,
				Store:          secret.NewMemoryStore(),
				AvailMemoryMB:  func() (int, bool) { return 8192, true },
				ForgeFactory: func(context.Context, model.Config, model.RepoConfig, secret.Store) (forge.Forge, error) {
					return fg, nil
				},
				ReviewFunc: func(context.Context, review.RunRequest) (review.RunResult, error) {
					return review.RunResult{}, nil
				},
				OnEvent: func(ev daemon.Event) {
					select {
					case evCh <- ev:
					default:
					}
				},
			})
			if err != nil {
				t.Fatalf("daemon.New: %v", err)
			}

			ctx, cancel := context.WithCancel(context.Background())
			runDone := make(chan error, 1)
			go func() { runDone <- d.Run(ctx) }()
			t.Cleanup(func() {
				cancel()
				<-runDone
			})

			readyTimer := time.NewTimer(5 * time.Second)
			defer readyTimer.Stop()
			for {
				select {
				case ev := <-evCh:
					if ev.Event == "daemon.ready" {
						goto ready
					}
				case <-readyTimer.C:
					t.Fatal("timed out waiting for daemon.ready")
				}
			}
		ready:

			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					fg.Mu.Lock()
					fg.ReviewsByPR[7] = tc.reviews(mode.id.Login)
					fg.Mu.Unlock()

					var stdout, stderr bytes.Buffer
					code := cli.RunCheck([]string{"acme/api", "7", "--config", cfgPath, "--json"}, &stdout, &stderr)
					if code != tc.wantCode {
						t.Fatalf("delegated CLI exit = %d, want %d (stdout=%q stderr=%q)", code, tc.wantCode, stdout.String(), stderr.String())
					}
					var p nomarkCheckPayload
					if err := json.Unmarshal(stdout.Bytes(), &p); err != nil {
						t.Fatalf("invalid JSON %q: %v", stdout.String(), err)
					}
					assertNoMarkCheckPayload(t, tc, headSHA, p)
				})
			}
		})
	}
}
