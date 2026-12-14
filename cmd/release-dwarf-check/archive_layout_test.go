package main

import (
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/nightgauge/nightgauge/internal/shippedfiles"
)

// goreleaserArchiveFile is one archives[].files entry: a bare glob, or the
// object form with a destination.
type goreleaserArchiveFile struct {
	Src         string `yaml:"src"`
	Dst         string `yaml:"dst"`
	StripParent bool   `yaml:"strip_parent"`
	Info        struct {
		Mode os.FileMode `yaml:"mode"`
	} `yaml:"info"`
}

func (f *goreleaserArchiveFile) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind == yaml.ScalarNode {
		f.Src = n.Value
		return nil
	}
	type plain goreleaserArchiveFile
	return n.Decode((*plain)(f))
}

// archiveLayout maps each archive path the .goreleaser.yml archives would
// contain to the archive entry that put it there, by expanding each entry's
// glob against the checkout the way GoReleaser does.
func archiveLayout(t *testing.T) map[string]goreleaserArchiveFile {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(repoRoot, ".goreleaser.yml"))
	if err != nil {
		t.Fatalf("HARNESS ERROR: %v", err)
	}
	var cfg struct {
		Archives []struct {
			Files []goreleaserArchiveFile `yaml:"files"`
		} `yaml:"archives"`
	}
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		t.Fatalf("HARNESS ERROR: parse .goreleaser.yml: %v", err)
	}
	if len(cfg.Archives) == 0 {
		t.Fatal("HARNESS ERROR: .goreleaser.yml declares no archives; the layout check would check nothing")
	}
	layout := map[string]goreleaserArchiveFile{}
	for i, a := range cfg.Archives {
		if len(a.Files) == 0 {
			t.Errorf("archives[%d] lists no files: the shipped payloads are missing from it", i)
		}
		for _, f := range a.Files {
			matches, err := expandArchiveGlob(f.Src)
			if err != nil {
				t.Fatalf("archives[%d] glob %q: %v", i, f.Src, err)
			}
			for _, m := range matches {
				rel, err := filepath.Rel(repoRoot, m)
				if err != nil {
					t.Fatal(err)
				}
				dst := filepath.ToSlash(rel)
				if f.StripParent {
					dst = filepath.Base(m)
				}
				if f.Dst != "" {
					dst = path.Join(f.Dst, dst)
				}
				// strip_parent flattens to basenames, so two sources can
				// land on one archive path and the later silently wins.
				if prev, ok := layout[dst]; ok && prev.Src != f.Src {
					t.Errorf("archive path %s is written by both %s and %s", dst, prev.Src, f.Src)
				}
				layout[dst] = f
			}
		}
	}
	return layout
}

// expandArchiveGlob expands one archives[].files glob against the checkout.
// filepath.Glob does not recurse, so the one ** form this config uses,
// `<dir>/**` (every file under <dir>, at any depth), is expanded by walking.
// Any other ** form is refused rather than modelled: GoReleaser's
// `<dir>/**/*` skips the files directly in <dir> (#3774 lost
// skills/README.md that way), and a model that guessed otherwise would pass
// an archive that lacks them.
func expandArchiveGlob(src string) ([]string, error) {
	if !strings.Contains(src, "**") {
		return filepath.Glob(filepath.Join(repoRoot, filepath.FromSlash(src)))
	}
	dir, ok := strings.CutSuffix(src, "/**")
	if !ok || strings.ContainsAny(dir, "*?[") {
		return nil, fmt.Errorf("unsupported ** form; write <dir>/** to ship every file under <dir>")
	}
	var matches []string
	err := filepath.WalkDir(filepath.Join(repoRoot, filepath.FromSlash(dir)), func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		matches = append(matches, p)
		return nil
	})
	return matches, err
}

// TestReleaseArchiveShipsNoSkills (#3798): no release archive carries a
// skills/ path. VirusTotal's script analysis flagged the rc.11 tarballs that
// did; scripts/verify-archive-binaries.sh enforces the same on the built
// archives.
func TestReleaseArchiveShipsNoSkills(t *testing.T) {
	layout := archiveLayout(t)
	if len(layout) == 0 {
		t.Fatalf("HARNESS ERROR: the archive layout is empty; the check would check nothing")
	}
	for dst, f := range layout {
		if dst == "skills" || strings.HasPrefix(dst, "skills/") {
			t.Errorf("the release archive ships %s; release archives must not carry skills/ (#3798)", dst)
		}
		// A dst or strip_parent can move a skill file off the skills/ path.
		if src := path.Clean(f.Src); src == "skills" || strings.HasPrefix(src, "skills/") {
			t.Errorf("the release archive ships %s from %s; release archives must not carry skills/ (#3798)", dst, f.Src)
		}
	}
}

// TestReleaseArchiveShipsTheScriptPayloads (#3383): every release archive
// carries the whole OpenCode plugin tree and the pre-push hook at the paths
// internal/shippedfiles looks for beside the binary. strip_parent flattens a
// glob to basenames, so a plugin file in a directory no entry covers would
// silently go missing from the archive; this test walks the source tree.
func TestReleaseArchiveShipsTheScriptPayloads(t *testing.T) {
	layout := archiveLayout(t)

	src := filepath.Join(repoRoot, filepath.FromSlash(shippedfiles.OpenCodePluginSource))
	var want []string
	err := filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		want = append(want, path.Join(shippedfiles.OpenCodePlugin, filepath.ToSlash(rel)))
		return nil
	})
	if err != nil {
		t.Fatalf("HARNESS ERROR: walk %s: %v", src, err)
	}
	if len(want) == 0 {
		t.Fatalf("HARNESS ERROR: no files under %s; the check would check nothing", src)
	}
	sort.Strings(want)
	for _, w := range want {
		if _, ok := layout[w]; !ok {
			t.Errorf("the release archive does not ship %s: add a .goreleaser.yml archives.files entry for it", w)
		}
	}
	// The binary refuses a shipped tree whose digest is not the source's, so
	// an extra file under opencode-plugin/ breaks every OpenCode stage too.
	wantSet := map[string]bool{}
	for _, w := range want {
		wantSet[w] = true
	}
	for dst := range layout {
		if strings.HasPrefix(dst, shippedfiles.OpenCodePlugin+"/") && !wantSet[dst] {
			t.Errorf("the release archive ships %s, which is not in %s", dst, shippedfiles.OpenCodePluginSource)
		}
	}

	hook, ok := layout[shippedfiles.PrePushHook]
	switch {
	case !ok:
		t.Errorf("the release archive does not ship %s", shippedfiles.PrePushHook)
	case hook.Src != shippedfiles.PrePushHookSource:
		t.Errorf("%s comes from %s, want %s", shippedfiles.PrePushHook, hook.Src, shippedfiles.PrePushHookSource)
	case hook.Info.Mode != 0o755:
		t.Errorf("%s ships with mode %o, want 755: the installed hook must be executable", shippedfiles.PrePushHook, hook.Info.Mode)
	}
}

// TestExpandArchiveGlobRefusesLossyDoubleStar pins the archive-glob model's
// refusal (#3774): GoReleaser's `<dir>/**/<pattern>` skips the files directly
// in <dir>, so the model must not accept it.
func TestExpandArchiveGlobRefusesLossyDoubleStar(t *testing.T) {
	for _, src := range []string{"skills/**/*", "skills/**/SKILL.md", "*/**"} {
		if _, err := expandArchiveGlob(src); err == nil {
			t.Errorf("expandArchiveGlob(%q) = nil error, want a refusal", src)
		}
	}
	matches, err := expandArchiveGlob("skills/**")
	if err != nil {
		t.Fatalf("expandArchiveGlob(skills/**): %v", err)
	}
	want := filepath.Join(repoRoot, "skills", "README.md")
	if !slices.Contains(matches, want) {
		t.Errorf("expandArchiveGlob(skills/**) lacks %s, a file directly in skills/", want)
	}
}

// TestNotifierShipsOnlyInDarwinArchivesAndCask pins the #3249 packaging that
// #4103 asked for: one build per OS, the signed notifier app in the darwin
// archive only, and the cask's post-install hook clearing its quarantine.
func TestNotifierShipsOnlyInDarwinArchivesAndCask(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(repoRoot, ".goreleaser.yml"))
	if err != nil {
		t.Fatalf("HARNESS ERROR: %v", err)
	}
	var cfg struct {
		Builds []struct {
			ID   string   `yaml:"id"`
			Goos []string `yaml:"goos"`
		} `yaml:"builds"`
		Archives []struct {
			ID    string                  `yaml:"id"`
			IDs   []string                `yaml:"ids"`
			Files []goreleaserArchiveFile `yaml:"files"`
		} `yaml:"archives"`
		Casks []struct {
			Binaries []string `yaml:"binaries"`
			Hooks    struct {
				Post struct {
					Install string `yaml:"install"`
				} `yaml:"post"`
			} `yaml:"hooks"`
		} `yaml:"homebrew_casks"`
	}
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		t.Fatalf("HARNESS ERROR: parse .goreleaser.yml: %v", err)
	}

	buildOS := map[string][]string{}
	for _, b := range cfg.Builds {
		buildOS[b.ID] = b.Goos
	}
	osOf := func(ids []string) []string {
		var out []string
		for _, id := range ids {
			goos, ok := buildOS[id]
			if !ok {
				t.Errorf("archive selects build id %q, which .goreleaser.yml does not declare", id)
			}
			out = append(out, goos...)
		}
		sort.Strings(out)
		return slices.Compact(out)
	}

	const notifier = "nightgauge-notifier"
	darwinArchives, linuxArchives := 0, 0
	for _, a := range cfg.Archives {
		hasNotifier := false
		for _, f := range a.Files {
			if strings.Contains(f.Src, notifier) || strings.Contains(f.Dst, notifier) {
				hasNotifier = true
				if f.Src != "bin/nightgauge-notifier.app" || f.Dst != "nightgauge-notifier.app" {
					t.Errorf("archive %q notifier entry is src=%q dst=%q, want src=bin/nightgauge-notifier.app dst=nightgauge-notifier.app",
						a.ID, f.Src, f.Dst)
				}
			}
		}
		goos := osOf(a.IDs)
		switch {
		case slices.Equal(goos, []string{"darwin"}):
			darwinArchives++
			if !hasNotifier {
				t.Errorf("darwin archive %q does not carry bin/nightgauge-notifier.app (#3249)", a.ID)
			}
		case slices.Equal(goos, []string{"linux"}):
			linuxArchives++
			if hasNotifier {
				t.Errorf("linux archive %q carries the notifier app; only darwin archives may", a.ID)
			}
		default:
			t.Errorf("archive %q selects builds for %v; each archive must select exactly one OS so only darwin carries the notifier", a.ID, goos)
		}
	}
	if darwinArchives != 1 || linuxArchives != 1 {
		t.Errorf("want one darwin and one linux archive, got %d darwin and %d linux", darwinArchives, linuxArchives)
	}

	if len(cfg.Casks) == 0 {
		t.Fatal("HARNESS ERROR: .goreleaser.yml declares no homebrew_casks")
	}
	cask := cfg.Casks[0]
	if !slices.Contains(cask.Binaries, "nightgauge") {
		t.Errorf("cask binaries = %v, want it to contain nightgauge", cask.Binaries)
	}
	clear := regexp.MustCompile(`/usr/bin/xattr".*"-dr", "com\.apple\.quarantine", "#\{staged_path\}/nightgauge-notifier\.app"`)
	if !clear.MatchString(cask.Hooks.Post.Install) {
		t.Errorf("cask post-install hook does not clear the notifier app's quarantine:\n%s", cask.Hooks.Post.Install)
	}
}
