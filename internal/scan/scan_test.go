package scan_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/hanzhad/pr-auto-review/internal/scan"
)

const (
	allowedNoreply = "12345+user@users.noreply.github.com"
	denyName       = "Synthetic Name"
)

func disallowedEmail() string { return "private" + "@" + "corp.invalid" }

func runGit(t *testing.T, dir string, env []string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	if env != nil {
		cmd.Env = env
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func initRepoWithCommit(t *testing.T, message, fileContent string) (string, string) {
	t.Helper()
	base := t.TempDir()
	repoDir := filepath.Join(base, "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatalf("mkdir repo: %v", err)
	}
	runGit(t, repoDir, nil, "init", "-b", "main")
	runGit(t, repoDir, nil, "config", "user.name", denyName)
	runGit(t, repoDir, nil, "config", "user.email", allowedNoreply)
	if err := os.WriteFile(filepath.Join(repoDir, "README.txt"), []byte(fileContent), 0o644); err != nil {
		t.Fatalf("write README.txt: %v", err)
	}
	runGit(t, repoDir, nil, "add", "README.txt")
	env := append(os.Environ(),
		"GIT_AUTHOR_NAME="+denyName,
		"GIT_AUTHOR_EMAIL="+allowedNoreply,
		"GIT_COMMITTER_NAME="+denyName,
		"GIT_COMMITTER_EMAIL="+allowedNoreply,
	)
	runGit(t, repoDir, env, "commit", "--no-gpg-sign", "-m", message)

	denyPath := filepath.Join(base, "deny.txt")
	if err := os.WriteFile(denyPath, []byte(denyName+"\n"), 0o644); err != nil {
		t.Fatalf("write deny.txt: %v", err)
	}
	return repoDir, denyPath
}

func TestSquashAndLoadDeny(t *testing.T) {
	if got := scan.Squash("A-B_c.D e\tf\n"); got != "abcdef" {
		t.Fatalf("Squash = %q, want %q", got, "abcdef")
	}

	denyPath := filepath.Join(t.TempDir(), "deny.txt")
	content := "First Term\n\n  ---  \nSecond_Term.Name\n"
	if err := os.WriteFile(denyPath, []byte(content), 0o644); err != nil {
		t.Fatalf("write deny file: %v", err)
	}
	terms, err := scan.LoadDeny(denyPath)
	if err != nil {
		t.Fatalf("LoadDeny error: %v", err)
	}
	want := []scan.DenyTerm{
		{Line: 1, Term: "firstterm"},
		{Line: 4, Term: "secondtermname"},
	}
	if !slices.Equal(terms, want) {
		t.Fatalf("LoadDeny = %+v, want %+v", terms, want)
	}
	if _, err := scan.LoadDeny(filepath.Join(t.TempDir(), "missing.txt")); err == nil {
		t.Fatal("expected error for missing deny file")
	}
}

func TestScanTextCategories(t *testing.T) {
	deny := []scan.DenyTerm{{Line: 1, Term: "syntheticname"}}
	cases := []struct {
		name    string
		line    string
		wantCat string
	}{
		{"github-classic-token", "ghp_" + strings.Repeat("a", 36), "token"},
		{"github-pat-token", "github_pat_" + strings.Repeat("b", 22), "token"},
		{"anthropic-token", "sk-ant-" + strings.Repeat("c", 20), "token"},
		{"aws-token", "AKIA" + strings.Repeat("A", 16), "token"},
		{"slack-token", "xoxb-" + strings.Repeat("1", 10), "token"},
		{"pem-key", "-----BEGIN " + "RSA PRIVATE KEY-----", "token"},
		{"unix-home", "/ho" + "me/alice/project", "home path"},
		{"macos-home", "/Us" + "ers/bob/src", "home path"},
		{"windows-home", "C:\\Us" + "ers\\carol\\file", "home path"},
		{"disallowed-email", "contact " + disallowedEmail(), "email"},
		{"cross-repo-ref", "see " + "corp" + "/secret#12", "issue reference"},
		{"cross-repo-url", "https://github.com/" + "corp" + "/secret/pull/4", "issue reference"},
		{"bare-issue-over-99", "fixes " + "#" + "100", "issue reference"},
		{"adr-ref", "see " + "ADR-" + "001", "issue reference"},
		{"docs-00-ref", "see " + "docs/00" + "1-spec.md", "issue reference"},
		{"deny-term", "authored by Synthetic-Name", "deny-list entry 1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			findings := scan.ScanText("f.txt", tc.line, deny, 1, nil)
			want := "f.txt:1: " + tc.wantCat
			if !slices.Contains(findings, want) {
				t.Fatalf("ScanText(%q) = %v, want %q", tc.name, findings, want)
			}
		})
	}
}

func TestScanTextAllowedAndExempt(t *testing.T) {
	allowedLines := []string{
		"/ho" + "me/node/app /ho" + "me/user/app /ho" + "me/runner/app",
		"noreply@github.com noreply@anthropic.com git@github.com",
		"12345+user@users.noreply.github.com dev@example.com dev@example.org dev@example.net",
		"hanzhad/pr-auto-review#52 https://github.com/hanzhad/pr-auto-review/issues/52",
		"acme/repo#12 other/demo#42 example/app#7",
		"issue #99 color #123456 rgba #12345678",
	}
	for _, line := range allowedLines {
		if findings := scan.ScanText("clean.txt", line, nil, 1, nil); len(findings) != 0 {
			t.Errorf("expected no findings for allowed line, got %v", findings)
		}
	}

	deny := []scan.DenyTerm{{Line: 1, Term: "12345user"}}
	exempt := func(string) bool { return true }
	if findings := scan.ScanText("meta", allowedNoreply, deny, 5, exempt); len(findings) != 0 {
		t.Fatalf("expected exempt allowed email to skip deny check, got %v", findings)
	}
	got := scan.ScanText("body.txt", "ok\n"+disallowedEmail(), nil, 10, nil)
	want := []string{"body.txt:11: email"}
	if !slices.Equal(got, want) {
		t.Fatalf("ScanText with start=10 = %v, want %v", got, want)
	}
}

func TestScanName(t *testing.T) {
	deny := []scan.DenyTerm{{Line: 1, Term: "secretproj"}}
	if got := scan.ScanName("[file name 1]", "dir/secret-proj.txt", deny); !slices.Equal(got, []string{"[file name 1]:0: deny-list entry 1"}) {
		t.Fatalf("ScanName deny = %v", got)
	}
	if got := scan.ScanName("[file name 2]", "ho"+"me/alice/notes.txt", nil); !slices.Equal(got, []string{"[file name 2]:0: home path"}) {
		t.Fatalf("ScanName home = %v", got)
	}
	if got := scan.ScanName("[file name 3]", "mail/"+disallowedEmail()+".txt", nil); !slices.Equal(got, []string{"[file name 3]:0: email"}) {
		t.Fatalf("ScanName email = %v", got)
	}
	if got := scan.ScanName("[file name 4]", "docs/ADR-"+"001.md", nil); len(got) != 0 {
		t.Fatalf("ScanName should ignore issue reference category, got %v", got)
	}
}

func TestScanTreeBinarySymlinkAndSingleFile(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "clean.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "bin.dat"), []byte{0x01, 0x00, 0x02}, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".git", "ignored.txt"), []byte(disallowedEmail()), 0o644); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "outside.txt")
	if err := os.WriteFile(target, []byte(disallowedEmail()), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(dir, "link.txt")); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	findings, err := scan.ScanTree(dir, nil)
	if err != nil {
		t.Fatalf("ScanTree error: %v", err)
	}
	want := []string{"bin.dat:0: binary file"}
	if !slices.Equal(findings, want) {
		t.Fatalf("ScanTree = %v, want %v", findings, want)
	}

	single, err := scan.ScanTree(filepath.Join(dir, "clean.txt"), nil)
	if err != nil || len(single) != 0 {
		t.Fatalf("ScanTree single clean file = %v, err=%v", single, err)
	}
}

func TestScanHistoryCoAuthorAndDenyList(t *testing.T) {
	t.Run("coauthor-allowed-email-exempts-display-name", func(t *testing.T) {
		msg := "feat: add squash commit\n\nCo-authored-by: " + denyName + " <" + allowedNoreply + ">\n"
		repoDir, denyPath := initRepoWithCommit(t, msg, "hello\n")
		deny, err := scan.LoadDeny(denyPath)
		if err != nil {
			t.Fatal(err)
		}
		findings, err := scan.ScanHistory(repoDir, []string{"--all"}, deny)
		if err != nil {
			t.Fatalf("ScanHistory error: %v", err)
		}
		if len(findings) != 0 {
			t.Fatalf("expected 0 findings, got %v", findings)
		}
	})

	t.Run("coauthor-disallowed-email-reports-findings", func(t *testing.T) {
		msg := "feat: add commit\n\nCo-authored-by: " + denyName + " <" + disallowedEmail() + ">\n"
		repoDir, denyPath := initRepoWithCommit(t, msg, "hello\n")
		deny, err := scan.LoadDeny(denyPath)
		if err != nil {
			t.Fatal(err)
		}
		findings, err := scan.ScanHistory(repoDir, []string{"--all"}, deny)
		if err != nil {
			t.Fatalf("ScanHistory error: %v", err)
		}
		joined := strings.Join(findings, "\n")
		if !strings.Contains(joined, "[message]:3: email") || !strings.Contains(joined, "[message]:3: deny-list entry 1") {
			t.Fatalf("unexpected findings:\n%s", joined)
		}
	})

	t.Run("deny-name-in-commit-body-reports-finding", func(t *testing.T) {
		msg := "feat: add commit\n\nMentions " + denyName + " in body.\n"
		repoDir, denyPath := initRepoWithCommit(t, msg, "hello\n")
		deny, err := scan.LoadDeny(denyPath)
		if err != nil {
			t.Fatal(err)
		}
		findings, err := scan.ScanHistory(repoDir, []string{"--all"}, deny)
		if err != nil {
			t.Fatalf("ScanHistory error: %v", err)
		}
		joined := strings.Join(findings, "\n")
		if !strings.Contains(joined, "[message]:3: deny-list entry 1") {
			t.Fatalf("unexpected findings:\n%s", joined)
		}
	})

	t.Run("coauthor-trailer-in-tree-file-reports-finding", func(t *testing.T) {
		trailer := "Co-authored-by: " + denyName + " <" + allowedNoreply + ">\n"
		repoDir, denyPath := initRepoWithCommit(t, "feat: add file\n", trailer)
		deny, err := scan.LoadDeny(denyPath)
		if err != nil {
			t.Fatal(err)
		}
		findings, err := scan.ScanTree(repoDir, deny)
		if err != nil {
			t.Fatalf("ScanTree error: %v", err)
		}
		if !slices.Contains(findings, "README.txt:1: deny-list entry 1") {
			t.Fatalf("unexpected findings: %v", findings)
		}
	})

	t.Run("coauthor-embedded-private-email-reports-finding", func(t *testing.T) {
		msg := "feat: add commit\n\nCo-authored-by: " + disallowedEmail() + " <" + allowedNoreply + ">\n"
		repoDir, denyPath := initRepoWithCommit(t, msg, "hello\n")
		deny, err := scan.LoadDeny(denyPath)
		if err != nil {
			t.Fatal(err)
		}
		findings, err := scan.ScanHistory(repoDir, []string{"--all"}, deny)
		if err != nil {
			t.Fatalf("ScanHistory error: %v", err)
		}
		joined := strings.Join(findings, "\n")
		if !strings.Contains(joined, "[message]:3: email") {
			t.Fatalf("unexpected findings:\n%s", joined)
		}
	})
}

func TestScanHistoryRangeAndBinaryPath(t *testing.T) {
	repoDir, _ := initRepoWithCommit(t, "feat: clean base\n", "hello\n")
	baseSHA := runGit(t, repoDir, nil, "rev-parse", "HEAD")

	if err := os.WriteFile(filepath.Join(repoDir, "blob.bin"), []byte{0x00, 0x01, 0x02}, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "notes.txt"), []byte("line1\n"+disallowedEmail()+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, repoDir, nil, "add", "blob.bin", "notes.txt")
	env := append(os.Environ(),
		"GIT_AUTHOR_NAME="+denyName,
		"GIT_AUTHOR_EMAIL="+allowedNoreply,
		"GIT_COMMITTER_NAME="+denyName,
		"GIT_COMMITTER_EMAIL="+allowedNoreply,
	)
	runGit(t, repoDir, env, "commit", "--no-gpg-sign", "-m", "feat: add files")

	findings, err := scan.ScanHistory(repoDir, []string{baseSHA + "..HEAD"}, nil)
	if err != nil {
		t.Fatalf("ScanHistory range error: %v", err)
	}
	joined := strings.Join(findings, "\n")
	if !strings.Contains(joined, "[path]:0: binary file") || !strings.Contains(joined, "[diff]:2: email") {
		t.Fatalf("unexpected range findings:\n%s", joined)
	}

	cleanRange, err := scan.ScanHistory(repoDir, []string{baseSHA, "-1"}, nil)
	if err != nil {
		t.Fatalf("ScanHistory base error: %v", err)
	}
	if len(cleanRange) != 0 {
		t.Fatalf("expected clean base commit, got %v", cleanRange)
	}
}
