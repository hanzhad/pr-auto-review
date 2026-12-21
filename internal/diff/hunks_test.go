package diff_test

import (
	"testing"

	"github.com/hanzhad/pr-auto-review/internal/diff"
)

func TestParseHunkLinesAddedContextAndDeleted(t *testing.T) {
	patch := "diff --git a/src/app.go b/src/app.go\n" +
		"index 1111111..2222222 100644\n" +
		"--- a/src/app.go\n" +
		"+++ b/src/app.go\n" +
		"@@ -1,4 +1,5 @@\n" +
		" package app\n" +
		" \n" +
		"-func Old() string { return \"v1\" }\n" +
		"+func New() string { return \"v2\" }\n" +
		"+func Extra() int { return 1 }\n" +
		" // end of hunk 1\n" +
		"@@ -20,3 +21,4 @@\n" +
		" func Second() {\n" +
		"+\tprintln(\"ok\")\n" +
		" }\n" +
		"+// tail without newline\n" +
		"\\ No newline at end of file\n" +
		"diff --git a/src/pure_delete.go b/src/pure_delete.go\n" +
		"index 3333333..4444444 100644\n" +
		"--- a/src/pure_delete.go\n" +
		"+++ b/src/pure_delete.go\n" +
		"@@ -10,2 +10,0 @@\n" +
		"-deleted line 1\n" +
		"-deleted line 2\n"

	dm := diff.ParseHunkLines(patch)

	// Hunk 1 right-side lines: 1 (context), 2 (context), 3 (added), 4 (added), 5 (context).
	for _, line := range []int{1, 2, 3, 4, 5} {
		if !dm.HasRightLine("src/app.go", line) {
			t.Errorf("HasRightLine(src/app.go, %d) = false, want true", line)
		}
	}
	// Hunk 2 right-side lines: 21 (context), 22 (added), 23 (context), 24 (added).
	for _, line := range []int{21, 22, 23, 24} {
		if !dm.HasRightLine("src/app.go", line) {
			t.Errorf("HasRightLine(src/app.go, %d) = false, want true", line)
		}
	}
	// Outside hunks, invalid lines, and line after No newline marker.
	for _, line := range []int{-1, 0, 6, 20, 25, 100} {
		if dm.HasRightLine("src/app.go", line) {
			t.Errorf("HasRightLine(src/app.go, %d) = true, want false", line)
		}
	}
	// Pure deletion hunk has no valid right-side lines.
	for _, line := range []int{9, 10, 11} {
		if dm.HasRightLine("src/pure_delete.go", line) {
			t.Errorf("HasRightLine(src/pure_delete.go, %d) = true, want false", line)
		}
	}
}

func TestParseHunkLinesSameHunk(t *testing.T) {
	patch := "diff --git a/src/app.go b/src/app.go\n" +
		"--- a/src/app.go\n" +
		"+++ b/src/app.go\n" +
		"@@ -1,2 +1,3 @@\n" +
		" line1\n" +
		"+line2\n" +
		" line3\n" +
		"@@ -15,2 +16,3 @@\n" +
		" line16\n" +
		"+line17\n" +
		" line18\n"

	dm := diff.ParseHunkLines(patch)

	if !dm.SameHunk("src/app.go", 1, 3) {
		t.Error("SameHunk(1, 3) = false, want true")
	}
	if !dm.SameHunk("src/app.go", 2, 2) {
		t.Error("SameHunk(2, 2) = false, want true")
	}
	if !dm.SameHunk("src/app.go", 16, 18) {
		t.Error("SameHunk(16, 18) = false, want true")
	}
	// Cross-hunk range must be false.
	if dm.SameHunk("src/app.go", 2, 17) {
		t.Error("SameHunk(2, 17) across hunks = true, want false")
	}
	// Invalid lines or unknown files must be false.
	for _, tc := range [][2]int{{0, 2}, {2, 99}, {10, 12}, {3, 1}} {
		if dm.SameHunk("src/app.go", tc[0], tc[1]) {
			t.Errorf("SameHunk(%d, %d) = true, want false", tc[0], tc[1])
		}
	}
	if dm.SameHunk("src/missing.go", 1, 2) {
		t.Error("SameHunk(missing file) = true, want false")
	}
}

func TestParseHunkLinesDeletedFileBinaryAndEmpty(t *testing.T) {
	patch := "diff --git a/old.go b/old.go\n" +
		"deleted file mode 100644\n" +
		"index 1111111..0000000\n" +
		"--- a/old.go\n" +
		"+++ /dev/null\n" +
		"@@ -1,2 +0,0 @@\n" +
		"-package old\n" +
		"-var x = 1\n" +
		"diff --git a/assets/logo.png b/assets/logo.png\n" +
		"index 1111111..2222222 100644\n" +
		"Binary files a/assets/logo.png and b/assets/logo.png differ\n" +
		"diff --git a/assets/data.bin b/assets/data.bin\n" +
		"GIT binary patch\n" +
		"literal 4\n" +
		"LcmZQzU|<0R00031\n"

	dm := diff.ParseHunkLines(patch)
	for _, p := range []string{"old.go", "assets/logo.png", "assets/data.bin"} {
		for _, line := range []int{0, 1, 2} {
			if dm.HasRightLine(p, line) {
				t.Errorf("HasRightLine(%q, %d) = true, want false", p, line)
			}
		}
	}

	empty := diff.ParseHunkLines("")
	if empty.HasRightLine("src/app.go", 1) || empty.SameHunk("src/app.go", 1, 2) {
		t.Error("empty DiffMap must return false for HasRightLine and SameHunk")
	}
}

func TestParseHunkLinesPathNormalization(t *testing.T) {
	patch := "diff --git a/internal/pkg/service.go b/internal/pkg/service.go\n" +
		"--- a/internal/pkg/service.go\n" +
		"+++ b/internal/pkg/service.go\n" +
		"@@ -5,2 +5,3 @@\n" +
		" func Run() {\n" +
		"+\tstep()\n" +
		" }\n"

	dm := diff.ParseHunkLines(patch)
	for _, variant := range []string{
		"internal/pkg/service.go",
		"./internal/pkg/service.go",
		"b/internal/pkg/service.go",
	} {
		if !dm.HasRightLine(variant, 6) {
			t.Errorf("HasRightLine(%q, 6) = false, want true", variant)
		}
		if !dm.SameHunk(variant, 5, 7) {
			t.Errorf("SameHunk(%q, 5, 7) = false, want true", variant)
		}
	}
}
