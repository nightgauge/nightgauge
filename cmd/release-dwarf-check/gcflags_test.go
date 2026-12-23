package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// The Linux amd64 release CLI compiles first-party packages without inlining,
// which keeps it under the stripped-size limit (#4369, docs/RELEASE_BINARIES.md
// "First-party inlining"). Every Linux release path carries exactly this
// argument; the darwin targets and build-cli carry no gcflags at all.
const (
	linuxGcflagsArg = "-gcflags=" + linuxGcflags
	linuxGcflags    = modulePath + "/...=-l"
)

// The reasons gcflagsProblems reports.
const (
	gcflagsMissing   = "missing " + linuxGcflagsArg
	gcflagsRepeated  = "gcflags given more than once"
	gcflagsAll       = "all= pattern also changes the standard library and modules"
	gcflagsNoPattern = "no package pattern"
	gcflagsNoOpt     = "-N turns off optimization"
	gcflagsNotExact  = "not exactly " + linuxGcflagsArg
	gcflagsForbidden = "gcflags on a build that must not carry it"
	gcflagsUnlisted  = "new build: list it in gcflags_test.go as carrying the argument or not"
	gcflagsReference = "want one $(RELEASE_LINUX_GCFLAGS) reference, in build-release-linux-amd64"
)

// gcflagsProblems lists what is wrong with the gcflags among a build's
// arguments. required is true for the Linux release builds, false for the rest.
func gcflagsProblems(args []string, required bool) []string {
	var hits []string
	for _, a := range args {
		if strings.Contains(a, "gcflags") {
			hits = append(hits, a)
		}
	}
	if !required {
		if len(hits) > 0 {
			return []string{gcflagsForbidden}
		}
		return nil
	}
	if len(hits) == 0 {
		return []string{gcflagsMissing}
	}
	var p []string
	if len(hits) > 1 {
		p = append(p, gcflagsRepeated)
	}
	for _, h := range hits {
		if h == linuxGcflagsArg {
			continue
		}
		p = append(p, gcflagsNotExact)
		_, value, _ := strings.Cut(h, "gcflags=")
		if strings.HasPrefix(value, "all=") {
			p = append(p, gcflagsAll)
		}
		if strings.HasPrefix(value, "-") {
			p = append(p, gcflagsNoPattern)
		}
		if _, flags, ok := strings.Cut(value, "=-"); ok && slices.Contains(strings.Fields("-"+flags), "-N") {
			p = append(p, gcflagsNoOpt)
		}
	}
	return p
}

// shellArgs splits a build line into arguments, honoring single and double
// quotes, so a quoted flag list stays one argument as it does in the shell.
func shellArgs(line string) []string {
	var args []string
	var cur strings.Builder
	var quote rune
	started := false
	for _, r := range line {
		switch {
		case quote != 0 && r == quote:
			quote = 0
		case quote != 0:
			cur.WriteRune(r)
		case r == '\'' || r == '"':
			quote, started = r, true
		case r == ' ' || r == '\t':
			if started {
				args = append(args, cur.String())
				cur.Reset()
				started = false
			}
		default:
			cur.WriteRune(r)
			started = true
		}
	}
	if started {
		args = append(args, cur.String())
	}
	return args
}

// checkBuilds applies gcflagsProblems to each build named in required and
// returns its problems by name. A build the source no longer has is a harness
// error, because the check would pass on nothing; a build not in required is a
// problem, because nobody has said whether it carries the argument.
func checkBuilds(t *testing.T, builds map[string][]string, required map[string]bool) map[string][]string {
	t.Helper()
	problems := map[string][]string{}
	for name, req := range required {
		args, ok := builds[name]
		if !ok {
			t.Fatalf("HARNESS ERROR: no build named %q among %v", name, builds)
		}
		if p := gcflagsProblems(args, req); len(p) > 0 {
			problems[name] = p
		}
	}
	for name := range builds {
		if _, ok := required[name]; !ok {
			problems[name] = []string{gcflagsUnlisted}
		}
	}
	return problems
}

func makefileGcflagsProblems(t *testing.T, src string) map[string][]string {
	t.Helper()
	mk := filepath.Join(t.TempDir(), "Makefile")
	if err := os.WriteFile(mk, []byte(src), 0o644); err != nil {
		t.Fatalf("HARNESS ERROR: %v", err)
	}
	out, err := runMake(t, "-f", mk, "-n", "build-cli", "build-release-targets", "VERSION="+testVersion)
	if err != nil {
		t.Fatalf("HARNESS ERROR: make -n: %v\n%s", err, out)
	}
	builds := map[string][]string{}
	for _, l := range goBuildLines(t, out) {
		args := shellArgs(l)
		i := slices.Index(args, "-o")
		if i < 0 || i+1 == len(args) {
			t.Fatalf("HARNESS ERROR: go build line has no -o: %s", l)
		}
		name := filepath.Base(args[i+1])
		if _, dup := builds[name]; dup {
			t.Fatalf("HARNESS ERROR: two go build lines write %s", name)
		}
		builds[name] = args
	}
	problems := checkBuilds(t, builds, map[string]bool{
		"nightgauge-linux-amd64":  true,
		"nightgauge":              false,
		"nightgauge-darwin-arm64": false,
		"nightgauge-darwin-amd64": false,
	})
	// make -n above expands only these targets; the count covers the rest.
	if strings.Count(src, "$(RELEASE_LINUX_GCFLAGS)") > 1 {
		problems["Makefile"] = append(problems["Makefile"], gcflagsReference)
	}
	return problems
}

func goreleaserGcflagsProblems(t *testing.T, src string) map[string][]string {
	t.Helper()
	var cfg struct {
		Builds []struct {
			ID      string   `yaml:"id"`
			Flags   []string `yaml:"flags"`
			Gcflags []string `yaml:"gcflags"`
		} `yaml:"builds"`
	}
	if err := yaml.Unmarshal([]byte(src), &cfg); err != nil {
		t.Fatalf("HARNESS ERROR: parse .goreleaser.yml: %v", err)
	}
	builds := map[string][]string{}
	for _, b := range cfg.Builds {
		args := slices.Clone(b.Flags)
		// GoReleaser passes each gcflags item as -gcflags=<item>.
		for _, g := range b.Gcflags {
			args = append(args, "-gcflags="+g)
		}
		builds[b.ID] = args
	}
	return checkBuilds(t, builds, map[string]bool{"linux": true, "darwin": false})
}

func cleanInstallGcflagsProblems(t *testing.T, src string) map[string][]string {
	t.Helper()
	lines := bundledBuildLines(src)
	if len(lines) != 1 {
		t.Fatalf("HARNESS ERROR: want one go build line targeting dist/bin/nightgauge in %s, got %d", cleanInstallScript, len(lines))
	}
	return checkBuilds(t, map[string][]string{"bundled": shellArgs(lines[0])}, map[string]bool{"bundled": true})
}

// gcflagsPaths are the files that build a release CLI, each with its checker.
var gcflagsPaths = map[string]func(*testing.T, string) map[string][]string{
	"Makefile":         makefileGcflagsProblems,
	".goreleaser.yml":  goreleaserGcflagsProblems,
	cleanInstallScript: cleanInstallGcflagsProblems,
}

func readRepoFile(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(repoRoot, name))
	if err != nil {
		t.Fatalf("HARNESS ERROR: %v", err)
	}
	return string(b)
}

func TestGcflagsOnlyOnLinuxReleaseBuilds(t *testing.T) {
	for file, check := range gcflagsPaths {
		for build, p := range check(t, readRepoFile(t, file)) {
			t.Errorf("%s: build %s: %s (see %s)", file, build, strings.Join(p, "; "), record)
		}
	}
	// go build accepts a pattern that matches no package, so a renamed module
	// would leave the argument in place and doing nothing.
	if !strings.HasPrefix(readRepoFile(t, "go.mod"), "module "+modulePath+"\n") {
		t.Errorf("go.mod's module is not %s, so %s matches nothing", modulePath, linuxGcflagsArg)
	}
}

func TestShellArgs(t *testing.T) {
	line := "A=1 go\tbuild -ldflags \"-X 'v=Edibu, LLC'\" 'x y'z \"\" -o out"
	want := []string{"A=1", "go", "build", "-ldflags", "-X 'v=Edibu, LLC'", "x yz", "", "-o", "out"}
	if got := shellArgs(line); !slices.Equal(got, want) {
		t.Errorf("shellArgs(%q) = %q, want %q", line, got, want)
	}
}

// TestGcflagsGuardRejects breaks each real file in one place and requires the
// guard to name the reason, for the broken build alone.
func TestGcflagsGuardRejects(t *testing.T) {
	const (
		makeVar    = "RELEASE_LINUX_GCFLAGS := " + linuxGcflagsArg + "\n"
		makeSet    = "RELEASE_LINUX_GCFLAGS := "
		makeRef    = " $(RELEASE_LINUX_GCFLAGS)"
		makeFlags  = "go build $(GOFLAGS_BUILD)"
		yamlItem   = "    gcflags:\n      - " + linuxGcflags + "\n"
		yamlSet    = "    gcflags:\n      - "
		yamlDarwin = "    flags:\n      - -trimpath\n"
		shellArg   = " " + linuxGcflagsArg + " "
		armBuild   = "GOARCH=arm64 " + makeFlags
		amdBuild   = "GOOS=darwin GOARCH=amd64 " + makeFlags
		cliBuild   = "\t" + makeFlags
		linuxOut   = "nightgauge-linux-amd64"
		targets    = "build-release-targets: check-release-client-id build-release-linux-amd64\n"
		testVet    = "\nvet:\n"
	)
	for _, tc := range []struct {
		name, file, old, new, build, reason string
	}{
		{"makefile missing", "Makefile", makeRef, "", linuxOut, gcflagsMissing},
		{"makefile all", "Makefile", makeVar, makeSet + "-gcflags=all=-l\n", linuxOut, gcflagsAll},
		{"makefile bare", "Makefile", makeVar, makeSet + "-gcflags=-l\n", linuxOut, gcflagsNoPattern},
		{"makefile -N", "Makefile", makeVar, makeSet + `"` + linuxGcflagsArg + ` -N"` + "\n", linuxOut, gcflagsNoOpt},
		{"makefile darwin arm64", "Makefile", armBuild, armBuild + " " + linuxGcflagsArg, "nightgauge-darwin-arm64", gcflagsForbidden},
		{"makefile darwin amd64", "Makefile", amdBuild, amdBuild + " " + linuxGcflagsArg, "nightgauge-darwin-amd64", gcflagsForbidden},
		{"makefile build-cli", "Makefile", cliBuild, cliBuild + " " + linuxGcflagsArg, "nightgauge", gcflagsForbidden},
		{"makefile new target", "Makefile", targets, targets + "\tgo build -o bin/nightgauge-linux-arm64 ./cmd/nightgauge\n", "nightgauge-linux-arm64", gcflagsUnlisted},
		{"makefile second reference", "Makefile", testVet, testVet + "\tgo build" + makeRef + " ./...\n", "Makefile", gcflagsReference},

		{"goreleaser missing", ".goreleaser.yml", yamlItem, "", "linux", gcflagsMissing},
		{"goreleaser all", ".goreleaser.yml", yamlItem, yamlSet + "all=-l\n", "linux", gcflagsAll},
		{"goreleaser bare", ".goreleaser.yml", yamlItem, yamlSet + "-l\n", "linux", gcflagsNoPattern},
		{"goreleaser -N", ".goreleaser.yml", yamlItem, yamlSet + linuxGcflags + " -N\n", "linux", gcflagsNoOpt},
		{"goreleaser doubled prefix", ".goreleaser.yml", yamlItem, yamlSet + linuxGcflagsArg + "\n", "linux", gcflagsNotExact},
		{"goreleaser repeated", ".goreleaser.yml", yamlItem, yamlItem + "      - " + linuxGcflags + "\n", "linux", gcflagsRepeated},

		{"clean install missing", cleanInstallScript, shellArg, " ", "bundled", gcflagsMissing},
		{"clean install all", cleanInstallScript, shellArg, " -gcflags=all=-l ", "bundled", gcflagsAll},
		{"clean install bare", cleanInstallScript, shellArg, " -gcflags=-l ", "bundled", gcflagsNoPattern},
		{"clean install -N", cleanInstallScript, shellArg, ` "` + linuxGcflagsArg + ` -N" `, "bundled", gcflagsNoOpt},
		// The linux build overrides gcflags, so this reaches darwin alone.
		{"goreleaser darwin", ".goreleaser.yml", yamlDarwin, yamlDarwin + yamlItem, "darwin", gcflagsForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := readRepoFile(t, tc.file)
			if n := strings.Count(src, tc.old); n != 1 {
				t.Fatalf("HARNESS ERROR: %s has %q %d times, want once", tc.file, tc.old, n)
			}
			got := gcflagsPaths[tc.file](t, strings.Replace(src, tc.old, tc.new, 1))
			if !slices.Contains(got[tc.build], tc.reason) {
				t.Errorf("problems for %s = %q, want one to be %q", tc.build, got[tc.build], tc.reason)
			}
			if len(got) != 1 {
				t.Errorf("problems reported for %d builds, want only %s: %q", len(got), tc.build, got)
			}
		})
	}
}
