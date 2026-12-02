package ci

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// TestVSCodeHostFailureUploadContract pins the vscode-host job's failure upload
// (#3281). The step runs only on a failed job, so no green run exercises it:
// without this pin a dropped include-hidden-files (the scratch workspaces and
// homes are dot-paths) or a renamed artifact would first surface on the merge
// group failure it exists to diagnose.
func TestVSCodeHostFailureUploadContract(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "ci.yml"))
	if err != nil {
		t.Fatalf("read ci.yml: %v", err)
	}
	var wf struct {
		Jobs map[string]struct {
			Steps []struct {
				Name string            `yaml:"name"`
				If   string            `yaml:"if"`
				Uses string            `yaml:"uses"`
				With map[string]string `yaml:"with"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(raw, &wf); err != nil {
		t.Fatalf("parse ci.yml: %v", err)
	}
	job, ok := wf.Jobs["vscode-host"]
	if !ok {
		t.Fatal("ci.yml has no vscode-host job")
	}
	found := false
	for _, st := range job.Steps {
		if !strings.Contains(st.Uses, "actions/upload-artifact") {
			continue
		}
		found = true
		if !strings.Contains(st.If, "failure()") {
			t.Errorf("upload must run only on failure, if=%q", st.If)
		}
		want := map[string]string{
			"name":                 "vscode-host-scratch-attempt-${{ github.run_attempt }}",
			"include-hidden-files": "true",
			"if-no-files-found":    "ignore",
			"retention-days":       "7",
		}
		for k, v := range want {
			if st.With[k] != v {
				t.Errorf("with.%s = %q, want %q", k, st.With[k], v)
			}
		}
		paths := strings.Split(strings.TrimSpace(st.With["path"]), "\n")
		wantPaths := []string{
			"${{ runner.temp }}/vscode-host.vscode-logs",
			"${{ runner.temp }}/nightgauge-host-*",
			"!${{ runner.temp }}/nightgauge-host-*/extensions",
			"!${{ runner.temp }}/nightgauge-host-*/**/CachedData",
			"!${{ runner.temp }}/nightgauge-host-*/**/Cache",
			"!${{ runner.temp }}/nightgauge-host-*/**/Code Cache",
			"!${{ runner.temp }}/nightgauge-host-*/**/GPUCache",
		}
		if strings.Join(paths, "\n") != strings.Join(wantPaths, "\n") {
			t.Errorf("path list = %q, want %q", paths, wantPaths)
		}
	}
	if !found {
		t.Fatal("vscode-host job has no upload-artifact step")
	}
}
