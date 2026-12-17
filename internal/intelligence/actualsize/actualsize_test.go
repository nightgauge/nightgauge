package actualsize

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/nightgauge/nightgauge/internal/gittest"
	"github.com/nightgauge/nightgauge/internal/layout"
	"github.com/nightgauge/nightgauge/internal/layout/layouttest"
)

func TestFiveBucketMatchesOutcomeServiceBoundaries(t *testing.T) {
	tests := []struct {
		lines int
		want  string
	}{
		{0, "XS"}, {75, "XS"}, {76, "S"}, {250, "S"},
		{251, "M"}, {750, "M"}, {751, "L"}, {1750, "L"},
		{1751, "XL"},
	}
	for _, tc := range tests {
		if got := FiveBucket(tc.lines, nil); got != tc.want {
			t.Errorf("FiveBucket(%d) = %q, want %q", tc.lines, got, tc.want)
		}
	}
}

func TestFiveBucketForDefaultsWithoutModel(t *testing.T) {
	for lines, want := range map[int]string{10: "XS", 100: "S", 500: "M", 1000: "L", 5000: "XL"} {
		if got := FiveBucketFor(t.TempDir(), lines); got != want {
			t.Errorf("FiveBucketFor(%d) = %q, want %q", lines, got, want)
		}
	}
}

func TestLearningBucketUsesLearnedThresholdsAndScoreVocabulary(t *testing.T) {
	root := layouttest.Repo(t)
	path := layouttest.CheckoutPath(t, root, layout.CheckoutComplexityModel)
	model := []byte("size_calibration:\n  XS:\n    expected_lines: 10\n  S:\n    expected_lines: 20\n  M:\n    expected_lines: 30\n  L:\n    expected_lines: 40\n")
	if err := os.WriteFile(path, model, 0o644); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		lines int
		want  string
	}{{10, "small"}, {30, "small"}, {31, "medium"}, {41, "large"}} {
		if got := LearningBucket(root, tc.lines); got != tc.want {
			t.Errorf("LearningBucket(%d) = %q, want %q", tc.lines, got, tc.want)
		}
	}
}

func TestMeasureLinesDistinguishesZeroFromFailure(t *testing.T) {
	root := t.TempDir()
	gittest.Run(t, root, "init", "-b", "main")
	gittest.Run(t, root, "config", "user.email", "test@example.com")
	gittest.Run(t, root, "config", "user.name", "Test User")
	path := filepath.Join(root, "file.txt")
	if err := os.WriteFile(path, []byte("base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "add", ".")
	gittest.Run(t, root, "commit", "-m", "base")
	if got, err := MeasureLines(root, "main"); err != nil || got != 0 {
		t.Fatalf("clean MeasureLines = %d, %v; want measured zero", got, err)
	}
	if err := os.WriteFile(path, []byte("base\none\ntwo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got, err := MeasureLines(root, "main"); err != nil || got != 2 {
		t.Fatalf("changed MeasureLines = %d, %v; want 2", got, err)
	}
	if _, err := MeasureLines(root, "missing"); err == nil {
		t.Fatal("MeasureLines against a missing base returned nil error")
	}
}

func TestMeasureLinesPrefersRemoteTrackingBaseOverStaleLocalBase(t *testing.T) {
	root := t.TempDir()
	gittest.Run(t, root, "init", "-b", "main")
	gittest.Run(t, root, "config", "user.email", "test@example.com")
	gittest.Run(t, root, "config", "user.name", "Test User")
	path := filepath.Join(root, "file.txt")
	if err := os.WriteFile(path, []byte("base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "add", ".")
	gittest.Run(t, root, "commit", "-m", "base")
	gittest.Run(t, root, "checkout", "-b", "upstream")
	if err := os.WriteFile(path, []byte("base\nupstream\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "commit", "-am", "upstream")
	gittest.Run(t, root, "update-ref", "refs/remotes/origin/main", "HEAD")
	gittest.Run(t, root, "checkout", "main")
	gittest.Run(t, root, "checkout", "-b", "feature", "origin/main")
	if err := os.WriteFile(path, []byte("base\nupstream\nfeature\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if got, err := MeasureLines(root, "main"); err != nil || got != 1 {
		t.Fatalf("MeasureLines against preferred origin/main = %d, %v; want only the 1 feature line", got, err)
	}
}

func TestMeasureLinesExcludesChangesAddedOnlyToAnAdvancedBase(t *testing.T) {
	root := t.TempDir()
	gittest.Run(t, root, "init", "-b", "main")
	gittest.Run(t, root, "config", "user.email", "test@example.com")
	gittest.Run(t, root, "config", "user.name", "Test User")
	if err := os.WriteFile(filepath.Join(root, "base.txt"), []byte("base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "add", ".")
	gittest.Run(t, root, "commit", "-m", "base")
	gittest.Run(t, root, "checkout", "-b", "feature")
	if err := os.WriteFile(filepath.Join(root, "feature.txt"), []byte("feature\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "add", ".")
	gittest.Run(t, root, "commit", "-m", "feature")

	// Advance origin/main on a sibling history after the feature fork. A direct
	// `git diff origin/main` sees both feature.txt and the missing upstream.txt;
	// the PR changeset contains only feature.txt.
	gittest.Run(t, root, "checkout", "main")
	if err := os.WriteFile(filepath.Join(root, "upstream.txt"), []byte("upstream\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "add", ".")
	gittest.Run(t, root, "commit", "-m", "upstream")
	gittest.Run(t, root, "update-ref", "refs/remotes/origin/main", "HEAD")
	gittest.Run(t, root, "checkout", "feature")

	if got, err := MeasureLines(root, "main"); err != nil || got != 1 {
		t.Fatalf("MeasureLines with advanced origin/main = %d, %v; want only the 1 feature line", got, err)
	}
}

// TestMeasureLinesMemoizesBaseResolution pins #4196: repeated measurements
// against unchanged refs resolve the merge-base once, a commit or a moved
// base ref re-resolves it, and the numstat diff always reads the live tree.
func TestMeasureLinesMemoizesBaseResolution(t *testing.T) {
	root := t.TempDir()
	gittest.Run(t, root, "init", "-q", "-b", "main")
	path := filepath.Join(root, "file.txt")
	write := func(s string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("base\n")
	gittest.Run(t, root, "add", ".")
	gittest.Run(t, root, "commit", "-q", "-m", "base")
	gittest.Run(t, root, "checkout", "-q", "-b", "feature")
	log := gittest.CountSpawns(t)

	measure := func(want int) {
		t.Helper()
		if got, err := MeasureLines(root, "main"); err != nil || got != want {
			t.Fatalf("MeasureLines = %d, %v; want %d", got, err, want)
		}
	}
	measure(0)
	write("base\none\n")
	measure(1) // worktree edit: same merge-base, fresh diff
	if n := log.Count("merge-base"); n != 1 {
		t.Fatalf("merge-base spawns on unchanged refs = %d, want 1", n)
	}

	gittest.Run(t, root, "commit", "-q", "-am", "feature")
	measure(1)
	if n := log.Count("merge-base"); n != 2 {
		t.Fatalf("merge-base spawns after a HEAD commit = %d, want 2", n)
	}

	// Moving the base ref to the feature tip moves the merge-base with it.
	gittest.Run(t, root, "update-ref", "refs/heads/main", "HEAD")
	measure(0)
	if n := log.Count("merge-base"); n != 3 {
		t.Fatalf("merge-base spawns after the base ref moved = %d, want 3", n)
	}

	// A fetch creating the preferred origin/main candidate re-resolves too.
	gittest.Run(t, root, "update-ref", "refs/remotes/origin/main", "HEAD~1")
	measure(1)
	if n := log.Count("merge-base"); n != 4 {
		t.Fatalf("merge-base spawns after origin/main appeared = %d, want 4", n)
	}
}
