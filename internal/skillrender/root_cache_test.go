package skillrender

import (
	"errors"
	"testing"
	"time"
)

// stubRootJudges swaps package-level seams, so tests using it must not call
// t.Parallel. It counts the uncached walks behind the root caches (#3669).
func stubRootJudges(t *testing.T, root string, err error) (bundleWalks, pluginWalks *int) {
	t.Helper()
	var b, p int
	origB, origP, origNow := bundleSkillsRootFn, pluginSkillsRootFn, rootCacheNow
	bundleSkillsRootFn = func(string) (string, error) { b++; return root, err }
	pluginSkillsRootFn = func(string, string) (string, error) { p++; return root, err }
	resetRootCaches()
	t.Cleanup(func() {
		bundleSkillsRootFn, pluginSkillsRootFn, rootCacheNow = origB, origP, origNow
		resetRootCaches()
	})
	return &b, &p
}

func TestRootCaches_ReuseAJudgedRootWithinTheTTL(t *testing.T) {
	bundleWalks, pluginWalks := stubRootJudges(t, "/trusted/skills", nil)
	for i := 0; i < 3; i++ {
		if root, err := ExecutableBundleRoot(); root != "/trusted/skills" || err != nil {
			t.Fatalf("bundle = %q, %v", root, err)
		}
		if root, err := PluginSkillsRoot(); root != "/trusted/skills" || err != nil {
			t.Fatalf("plugin = %q, %v", root, err)
		}
	}
	if *bundleWalks != 1 || *pluginWalks != 1 {
		t.Fatalf("walks: bundle %d, plugin %d; want 1 each", *bundleWalks, *pluginWalks)
	}
}

func TestRootCaches_JudgeAgainAfterTheTTL(t *testing.T) {
	bundleWalks, pluginWalks := stubRootJudges(t, "/trusted/skills", nil)
	now := time.Unix(1_000_000, 0)
	rootCacheNow = func() time.Time { return now }
	_, _ = ExecutableBundleRoot()
	_, _ = PluginSkillsRoot()
	now = now.Add(rootCacheTTL)
	_, _ = ExecutableBundleRoot()
	_, _ = PluginSkillsRoot()
	if *bundleWalks != 2 || *pluginWalks != 2 {
		t.Fatalf("walks: bundle %d, plugin %d; want 2 each after expiry", *bundleWalks, *pluginWalks)
	}
}

func TestRootCaches_CacheARefusalToo(t *testing.T) {
	refusal := &BundleRefusal{Candidate: "/c", Path: "/c", Kind: BundleRefusedWritable, Reason: "r"}
	bundleWalks, pluginWalks := stubRootJudges(t, "", refusal)
	for i := 0; i < 2; i++ {
		var got *BundleRefusal
		if _, err := ExecutableBundleRoot(); !errors.As(err, &got) {
			t.Fatalf("bundle err = %v, want the refusal", err)
		}
		if _, err := PluginSkillsRoot(); !errors.As(err, &got) {
			t.Fatalf("plugin err = %v, want the refusal", err)
		}
	}
	if *bundleWalks != 1 || *pluginWalks != 1 {
		t.Fatalf("walks: bundle %d, plugin %d; want 1 each", *bundleWalks, *pluginWalks)
	}
}

func TestRootCaches_DoNotCacheAnAbsentTree(t *testing.T) {
	bundleWalks, pluginWalks := stubRootJudges(t, "", nil)
	for i := 0; i < 2; i++ {
		_, _ = ExecutableBundleRoot()
		_, _ = PluginSkillsRoot()
	}
	if *bundleWalks != 2 || *pluginWalks != 2 {
		t.Fatalf("walks: bundle %d, plugin %d; want 2 each: absence is re-checked", *bundleWalks, *pluginWalks)
	}
}

func TestPluginRootCache_KeyedOnTheClaudeConfigDir(t *testing.T) {
	_, pluginWalks := stubRootJudges(t, "/trusted/skills", nil)
	t.Setenv(ClaudeConfigDirEnv, "/one")
	_, _ = PluginSkillsRoot()
	t.Setenv(ClaudeConfigDirEnv, "/two")
	_, _ = PluginSkillsRoot()
	if *pluginWalks != 2 {
		t.Fatalf("walks = %d, want 2: a different config dir is a different tree", *pluginWalks)
	}
}
