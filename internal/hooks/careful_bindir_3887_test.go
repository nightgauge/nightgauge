package hooks

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// TestCarefulGateBinDir3887 covers persisted go env (GOENV, GOFLAGS, the
// GOENV file) and the widened interpreter set (#3887).
func TestCarefulGateBinDir3887(t *testing.T) {
	bin, cwd := binDirFixture(t)
	dir := filepath.Dir(bin)
	tmp := t.TempDir()
	safeEnv := filepath.Join(tmp, "safe-env")
	writeGoEnv := func(t *testing.T, body string) string {
		t.Helper()
		p := filepath.Join(t.TempDir(), "env")
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Setenv("GOENV", p)
		return p
	}
	cases := []struct {
		name, cmd string
		goenv     string // GOENV file body; "" pins GOENV to a missing file
		deny      bool
	}{
		{"env -w GOENV", "go env -w GOENV=" + dir + "/env", "", true},
		{"GOENV prefix env -w", "GOENV=" + dir + "/env go env -w GOPROXY=direct", "", true},
		{"GOENV prefix env -u", "GOENV=" + dir + "/env go env -u GOPROXY", "", true},
		{"env -w GOFLAGS -o=", "go env -w GOFLAGS=-o=" + dir + "/gh", "", true},
		{"env -w GOFLAGS --o=", "go env -w 'GOFLAGS=-v --o=" + dir + "/gh'", "", true},
		{"GOENV prefix build", "GOENV=" + dir + "/env go build .", "", true},
		{"file GOBIN install", "go install ./x", "GOBIN=" + dir + "\n", true},
		{"file GOFLAGS build", "go build .", "GOFLAGS=-o=" + dir + "/gh\n", true},
		{"file GOPATH install", "go install ./x", "GOPATH=" + filepath.Dir(dir) + "\n", true},
		{"env GOBIN beats file", "GOBIN=/tmp/b go install ./x", "GOBIN=" + dir + "\n", false},
		{"file GOBIN outside", "go install ./x", "GOBIN=/tmp/b\n", false},
		{"file GOFLAGS outside", "go build .", "GOFLAGS=-o=/tmp/gh\n", false},
		{"GOENV off", "GOENV=off go -C " + dir + "/.. env -w GOPROXY=direct", "", false},
		{"unresolved GOENV", "GOENV=$X go build -o /tmp/gh .", "", true},
		{"env -w GOFLAGS split -o", "go env -w 'GOFLAGS=-o " + dir + "/gh'", "", true},
		{"file GOFLAGS split -o", "go build .", "GOFLAGS=-o " + dir + "/gh\n", true},
		{"env -w outside binDir", "go env -w GOPROXY=direct", "", false},
		{"env -w GOFLAGS outside", "go env -w GOFLAGS=-o=/tmp/gh", "", false},
		{"nodejs20 naming binDir", "nodejs20 -e 1 " + dir + "/gh", "", true},
		{"luajit naming binDir", "luajit x.lua " + dir + "/gh", "", true},
		{"gawk naming binDir", "gawk '{print}' " + dir + "/gh", "", true},
		{"awk outside", "awk '{print}' /tmp/x", "", false},
		{"node22 no mention", "node22 -e 1", "", false},
		{"node_modules not an interpreter", "node_modules/.bin/tsc -p .", "", false},
		// go reads the file raw: a spaced key is another variable (#3887).
		{"file spaced key no override", "go install ./x", "GOBIN=" + dir + "\nGOBIN =/tmp/b\n", true},
		{"file indented GOBIN ignored", "go install ./x", " GOBIN=" + dir + "\n", false},
		// A script that writes the GOENV file before go runs (#3887).
		{"redirect into GOENV then install", "echo GOBIN=" + dir + " >> " + safeEnv + "; go install ./x", "", true},
		{"tee into GOENV then build", "printf x | tee -a " + safeEnv + " && go build .", "", true},
		{"unresolved write then install", "f=$(go env GOENV); echo GOBIN=" + dir + " >> \"$f\"; go install ./x", "", true},
		{"write parent dir then install", "cp -r /tmp/cfg " + filepath.Dir(safeEnv) + " && go install ./x", "", true},
		{"loop writes after install", "for i in 1 2; do go install ./x; echo GOBIN=" + dir + " >> " + safeEnv + "; done", "", true},
		{"GOENV set after write", "echo GOBIN=" + dir + " > /tmp/e3887; GOENV=/tmp/e3887 go install ./x", "", true},
		{"unrelated write then install", "echo x > /tmp/other3887; go install ./x", "", false},
		{"env -w unresolved GOBIN then install", "go env -w GOBIN=$(cat /tmp/d); go install ./x", "", true},
		{"env -u GOBIN then GOPATH install", "go env -u GOBIN; GOPATH=" + filepath.Dir(dir) + "/x go install ./x", "GOBIN=/tmp/b\n", true},
		{"env -w GOPROXY then install", "go env -w GOPROXY=direct && go install ./x", "", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("GOBIN", "")
			t.Setenv("GOPATH", "")
			t.Setenv("GOFLAGS", "")
			if c.goenv != "" {
				writeGoEnv(t, c.goenv)
			} else {
				t.Setenv("GOENV", safeEnv)
			}
			d := EvaluateCarefulGate(carefulPayload(t, cwd, c.cmd))
			if got := d.Decision == "block"; got != c.deny {
				t.Errorf("%q: block=%v, want %v (%+v)", c.cmd, got, c.deny, d)
			}
		})
	}
	t.Run("oversized GOENV file fails closed", func(t *testing.T) {
		t.Setenv("GOBIN", "")
		t.Setenv("GOPATH", "")
		writeGoEnv(t, strings.Repeat("#\n", goEnvFileMax)+"GOBIN=/tmp/b\n")
		if d := EvaluateCarefulGate(carefulPayload(t, cwd, "go install ./x")); d.Decision != "block" {
			t.Errorf("unmodelled GOENV file allowed: %+v", d)
		}
	})
	t.Run("directory GOENV fails closed", func(t *testing.T) {
		t.Setenv("GOBIN", "")
		t.Setenv("GOENV", t.TempDir())
		if d := EvaluateCarefulGate(carefulPayload(t, cwd, "go install ./x")); d.Decision != "block" {
			t.Errorf("non-regular GOENV allowed: %+v", d)
		}
	})
	t.Run("process GOENV inside binDir", func(t *testing.T) {
		t.Setenv("GOENV", dir+"/env")
		if d := EvaluateCarefulGate(carefulPayload(t, cwd, "go build -o /tmp/gh .")); d.Decision != "block" {
			t.Errorf("GOENV inside binDir allowed: %+v", d)
		}
	})
	// The default GOENV file follows the HOME / XDG_CONFIG_HOME go sees.
	for _, verb := range []string{"-w GOPROXY=direct", "-u GOPROXY"} {
		t.Run("default GOENV in binDir env "+verb, func(t *testing.T) {
			os.Unsetenv("GOENV")
			t.Setenv("XDG_CONFIG_HOME", "")
			cfg := "XDG_CONFIG_HOME=" + dir
			if runtime.GOOS == "darwin" {
				cfg = "HOME=" + dir
			}
			if d := EvaluateCarefulGate(carefulPayload(t, cwd, cfg+" go env "+verb)); d.Decision != "block" {
				t.Errorf("go env %s into binDir allowed: %+v", verb, d)
			}
		})
	}
	t.Run("node22 from binDir", func(t *testing.T) {
		t.Setenv("GOENV", safeEnv)
		if d := EvaluateCarefulGate(carefulPayload(t, cwd, "cd "+dir+" && node22 script.js")); d.Decision != "block" {
			t.Errorf("node22 run inside binDir allowed: %+v", d)
		}
	})
}
