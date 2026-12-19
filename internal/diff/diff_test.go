package diff_test

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/hanzhad/pr-auto-review/internal/diff"
)

func makeHunk(aPath, bPath string, bodyLines int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "diff --git a/%s b/%s\nindex 1111111..2222222 100644\n--- a/%s\n+++ b/%s\n@@ -1 +1,%d @@\n",
		aPath, bPath, aPath, bPath, bodyLines)
	for i := 1; i <= bodyLines; i++ {
		fmt.Fprintf(&b, "+line %d\n", i)
	}
	return b.String()
}

func TestStripGenerated(t *testing.T) {
	keptApp := makeHunk("src/app.ts", "src/app.ts", 2)
	keptSnapshotSource := makeHunk("src/snapshot.ts", "src/snapshot.ts", 1)
	keptDocs := makeHunk("docs/yarn.lock.md", "docs/yarn.lock.md", 1)
	keptRenamedOutOfSnap := makeHunk("old/Name.snap", "src/Name.ts", 1)
	keptGitattributes := makeHunk(".gitattributes", ".gitattributes", 1)
	keptNegatedAttr := makeHunk("gen/kept.ts", "gen/kept.ts", 1)

	patch := strings.Join([]string{
		keptApp,
		makeHunk("src/__snapshots__/Chart.test.tsx.snap", "src/__snapshots__/Chart.test.tsx.snap", 3),
		makeHunk("package-lock.json", "package-lock.json", 4),
		makeHunk("npm-shrinkwrap.json", "npm-shrinkwrap.json", 1),
		makeHunk("yarn.lock", "yarn.lock", 1),
		makeHunk("web/pnpm-lock.yaml", "web/pnpm-lock.yaml", 1),
		makeHunk("bun.lockb", "bun.lockb", 1),
		makeHunk("__snapshots__/root.txt", "__snapshots__/root.txt", 1),
		makeHunk("crates/x/Cargo.lock", "crates/x/Cargo.lock", 1),
		makeHunk("poetry.lock", "poetry.lock", 1),
		makeHunk("uv.lock", "uv.lock", 1),
		makeHunk("Gemfile.lock", "Gemfile.lock", 1),
		makeHunk("go.sum", "go.sum", 1),
		makeHunk("composer.lock", "composer.lock", 1),
		keptSnapshotSource,
		keptDocs,
		keptRenamedOutOfSnap,
		makeHunk("src/Old.ts", "src/Old.snap", 1),
		"diff --git \"a/src/a\\tb.snap\" \"b/src/a\\tb.snap\"\n@@ -0,0 +1 @@\n+x\n",
		keptGitattributes,
		keptNegatedAttr,
		makeHunk("api/schema.json", "api/schema.json", 2),
		makeHunk("gen/client.ts", "gen/client.ts", 1),
		makeHunk("nested/a.pb.ts", "nested/a.pb.ts", 1),
	}, "")

	markedByAttributes := []string{"api/schema.json", "gen/client.ts", "nested/a.pb.ts"}
	stripped, dropped := diff.StripGenerated(patch, markedByAttributes)

	wantDropped := []diff.GeneratedFile{
		{Path: "src/__snapshots__/Chart.test.tsx.snap", Lines: 8},
		{Path: "package-lock.json", Lines: 9},
		{Path: "npm-shrinkwrap.json", Lines: 6},
		{Path: "yarn.lock", Lines: 6},
		{Path: "web/pnpm-lock.yaml", Lines: 6},
		{Path: "bun.lockb", Lines: 6},
		{Path: "__snapshots__/root.txt", Lines: 6},
		{Path: "crates/x/Cargo.lock", Lines: 6},
		{Path: "poetry.lock", Lines: 6},
		{Path: "uv.lock", Lines: 6},
		{Path: "Gemfile.lock", Lines: 6},
		{Path: "go.sum", Lines: 6},
		{Path: "composer.lock", Lines: 6},
		{Path: "src/Old.snap", Lines: 6},
		{Path: `src/a\tb.snap`, Lines: 3},
		{Path: "api/schema.json", Lines: 7},
		{Path: "gen/client.ts", Lines: 6},
		{Path: "nested/a.pb.ts", Lines: 6},
	}

	if !reflect.DeepEqual(dropped, wantDropped) {
		t.Fatalf("dropped mismatch:\ngot:  %+v\nwant: %+v", dropped, wantDropped)
	}

	wantKept := keptApp + keptSnapshotSource + keptDocs + keptRenamedOutOfSnap + keptGitattributes + keptNegatedAttr
	if stripped != wantKept {
		t.Fatalf("stripped patch mismatch:\ngot:\n%s\nwant:\n%s", stripped, wantKept)
	}

	onlyGenPatch := makeHunk("yarn.lock", "yarn.lock", 2)
	onlyStripped, onlyDropped := diff.StripGenerated(onlyGenPatch, nil)
	if onlyStripped != "" {
		t.Fatalf("only-generated stripped = %q, want empty", onlyStripped)
	}
	if !reflect.DeepEqual(onlyDropped, []diff.GeneratedFile{{Path: "yarn.lock", Lines: 7}}) {
		t.Fatalf("only-generated dropped = %+v", onlyDropped)
	}

	noneGenPatch := makeHunk("src/a.ts", "src/a.ts", 1)
	noneStripped, noneDropped := diff.StripGenerated(noneGenPatch, nil)
	if noneStripped != noneGenPatch {
		t.Fatalf("no-generated patch changed:\ngot:\n%s\nwant:\n%s", noneStripped, noneGenPatch)
	}
	if len(noneDropped) != 0 {
		t.Fatalf("no-generated dropped = %+v, want empty", noneDropped)
	}
}

func TestClassifyPaths(t *testing.T) {
	byNameCases := []struct {
		path string
		want diff.FileKind
	}{
		// source
		{"src/app.ts", diff.KindSource},
		{"lib/core.sh", diff.KindSource},
		{"main.go", diff.KindSource},
		{"README_not.c", diff.KindSource},
		// tests
		{"src/app.test.ts", diff.KindTests},
		{"src/a.spec.tsx", diff.KindTests},
		{"src/__tests__/a.ts", diff.KindTests},
		{"tests/a.py", diff.KindTests},
		{"pkg/a_test.go", diff.KindTests},
		{"test_a.py", diff.KindTests},
		// generated
		{"package-lock.json", diff.KindGenerated},
		{"web/yarn.lock", diff.KindGenerated},
		{"pnpm-lock.yaml", diff.KindGenerated},
		{"go.sum", diff.KindGenerated},
		{"Cargo.lock", diff.KindGenerated},
		{"src/a.snap", diff.KindGenerated},
		{"src/__snapshots__/a.txt", diff.KindGenerated},
		// docs
		{"README.md", diff.KindDocs},
		{"docs/guide.md", diff.KindDocs},
		{"notes.txt", diff.KindDocs},
		{"guide.rst", diff.KindDocs},
		{"a/b/page.mdx", diff.KindDocs},
		// config
		{".github/workflows/check.yml", diff.KindConfig},
		{"Dockerfile", diff.KindConfig},
		{"Dockerfile.dev", diff.KindConfig},
		{"docker-compose.yml", diff.KindConfig},
		{"deploy/compose.prod.yaml", diff.KindConfig},
		{"pyproject.toml", diff.KindConfig},
		{"tox.ini", diff.KindConfig},
		{".claude/settings.json", diff.KindConfig},
		{"package.json", diff.KindConfig},
		{"Makefile", diff.KindConfig},
		{"hooks/pre-push", diff.KindConfig},
		// migrations
		{"db/migrations/0001_init.py", diff.KindMigrations},
		{"prisma/schema.prisma", diff.KindMigrations},
		{"api/v1.proto", diff.KindMigrations},
		{"queries/report.sql", diff.KindMigrations},
		// vendored
		{"vendor/lib/a.js", diff.KindVendored},
		{"third_party/x/y.c", diff.KindVendored},
		{"web/jquery.min.js", diff.KindVendored},
		// precedence
		{"vendor/pkg/yarn.lock", diff.KindGenerated},
		{"tests/.github/workflows/x.yml", diff.KindConfig},
		{"tests/README.md", diff.KindTests},
	}

	for _, tc := range byNameCases {
		t.Run("path/"+tc.path, func(t *testing.T) {
			entries := diff.ClassifyPaths(makeHunk(tc.path, tc.path, 1), nil, nil)
			if len(entries) != 1 {
				t.Fatalf("expected 1 entry, got %d (%+v)", len(entries), entries)
			}
			if entries[0].Kind != tc.want {
				t.Errorf("ClassifyPaths(%q).Kind = %q, want %q", tc.path, entries[0].Kind, tc.want)
			}
		})
	}

	mixedPatch := strings.Join([]string{
		"diff --git a/old/name.ts b/new/name.ts\nsimilarity index 100%\nrename from old/name.ts\nrename to new/name.ts\n",
		"diff --git a/src/b.ts b/src/c.ts\nsimilarity index 80%\nrename from src/b.ts\nrename to src/c.ts\nindex 1..2 100644\n--- a/src/b.ts\n+++ b/src/c.ts\n@@ -1 +1,2 @@\n+x\n",
		"diff --git a/logo.png b/logo.png\nnew file mode 100644\nindex 0000000..1111111\nBinary files /dev/null and b/logo.png differ\n",
		"diff --git a/tool b/tool\nnew file mode 100755\nindex 0000000..1111111\nGIT binary patch\nliteral 3\nKcmZQz00000\n\n",
	}, "")

	gotMixed := diff.ClassifyPaths(mixedPatch, nil, nil)
	wantMixed := []diff.FileEntry{
		{Path: "new/name.ts", Kind: diff.KindRenamed, Lines: 4},
		{Path: "src/c.ts", Kind: diff.KindSource, Lines: 9},
		{Path: "logo.png", Kind: diff.KindBinary, Lines: 4},
		{Path: "tool", Kind: diff.KindBinary, Lines: 7},
	}
	if !reflect.DeepEqual(gotMixed, wantMixed) {
		t.Fatalf("mixed patch entries:\ngot:  %+v\nwant: %+v", gotMixed, wantMixed)
	}

	binLock := "diff --git a/yarn.lock b/yarn.lock\nBinary files a/yarn.lock and b/yarn.lock differ\n"
	gotBinLock := diff.ClassifyPaths(binLock, nil, nil)
	if len(gotBinLock) != 1 || gotBinLock[0].Kind != diff.KindGenerated {
		t.Fatalf("binary yarn.lock = %+v, want KindGenerated", gotBinLock)
	}

	attrPatch := makeHunk("third/lib.c", "third/lib.c", 1) + makeHunk("src/app.ts", "src/app.ts", 1)
	dropped := []diff.GeneratedFile{
		{Path: "pnpm-lock.yaml", Lines: 812},
		{Path: "gen/api.ts", Lines: 40},
	}
	gotAttr := diff.ClassifyPaths(attrPatch, []string{"third/lib.c"}, dropped)
	wantAttr := []diff.FileEntry{
		{Path: "third/lib.c", Kind: diff.KindVendored, Lines: 6},
		{Path: "src/app.ts", Kind: diff.KindSource, Lines: 6},
		{Path: "pnpm-lock.yaml", Kind: diff.KindGenerated, Lines: 812},
		{Path: "gen/api.ts", Kind: diff.KindGenerated, Lines: 40},
	}
	if !reflect.DeepEqual(gotAttr, wantAttr) {
		t.Fatalf("vendored+dropped entries:\ngot:  %+v\nwant: %+v", gotAttr, wantAttr)
	}
}

func TestCloseReadEstimate(t *testing.T) {
	cases := []struct {
		name    string
		entries []diff.FileEntry
		want    int
	}{
		{
			name: "source_config_migrations_19_tokens_per_line",
			entries: []diff.FileEntry{
				{Path: "a.go", Kind: diff.KindSource, Lines: 50},
				{Path: "b.yml", Kind: diff.KindConfig, Lines: 10},
				{Path: "c.sql", Kind: diff.KindMigrations, Lines: 10},
			},
			want: 1330,
		},
		{
			name: "non_close_read_kinds_excluded",
			entries: []diff.FileEntry{
				{Path: "a_test.go", Kind: diff.KindTests, Lines: 5000},
				{Path: "README.md", Kind: diff.KindDocs, Lines: 900},
				{Path: "pnpm-lock.yaml", Kind: diff.KindGenerated, Lines: 8000},
				{Path: "vendor/a.js", Kind: diff.KindVendored, Lines: 300},
				{Path: "logo.png", Kind: diff.KindBinary, Lines: 20},
				{Path: "moved.go", Kind: diff.KindRenamed, Lines: 4},
			},
			want: 0,
		},
		{
			name:    "empty",
			entries: nil,
			want:    0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := diff.CloseReadEstimate(tc.entries); got != tc.want {
				t.Errorf("CloseReadEstimate = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestPlanNeeded(t *testing.T) {
	const (
		planOver      = 1500
		planOverFiles = 40
		readBudget    = 150000
	)

	cases := []struct {
		name       string
		lines      int
		files      int
		tokens     int
		wantPlan   bool
		wantBudget bool
	}{
		{name: "exact_threshold_not_over", lines: 1500, files: 40, tokens: 150000, wantPlan: false, wantBudget: false},
		{name: "over_plan_over_lines", lines: 1501, files: 3, tokens: 1000, wantPlan: true, wantBudget: false},
		{name: "over_plan_over_files", lines: 20, files: 41, tokens: 1000, wantPlan: true, wantBudget: false},
		{name: "over_read_budget", lines: 100, files: 2, tokens: 150001, wantPlan: true, wantBudget: true},
		{name: "small_patch", lines: 30, files: 2, tokens: 570, wantPlan: false, wantBudget: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotPlan, gotBudget := diff.PlanNeeded(tc.lines, tc.files, tc.tokens, planOver, planOverFiles, readBudget)
			if gotPlan != tc.wantPlan || gotBudget != tc.wantBudget {
				t.Errorf("PlanNeeded(%d, %d, %d) = (%v, %v), want (%v, %v)",
					tc.lines, tc.files, tc.tokens, gotPlan, gotBudget, tc.wantPlan, tc.wantBudget)
			}
		})
	}
}
