package stages

import "testing"

// #3901: a command-and-flag span such as `unzip -d` is met by a line that
// holds the command word and, later on the line, each flag as its own word.
func TestVerifyACAgainstDiff_CommandFlagSpan3901(t *testing.T) {
	diffFor := func(added string) string {
		return "diff --git a/guard_test.go b/guard_test.go\n--- a/guard_test.go\n+++ b/guard_test.go\n@@ -1,0 +2 @@\n+" + added + "\n"
	}
	tests := []struct {
		name    string
		span    string
		added   string // the added line
		content string // the file on the branch
		want    string
	}{
		{"added line with argument between", "unzip -d", `{"unzip -o /tmp/a.zip -d dir"},`,
			"package g\n{\"unzip -o /tmp/a.zip -d dir\"},\n", ACMet},
		{"line already on the branch", "unzip -d", `var other = 1`,
			"package g\nvar other = 1\n{\"unzip -o /tmp/a.zip -d dir\"},\n", ACMet},
		{"tar -C", "tar -C", `{"tar -xf a.tar -C dir"},`,
			"package g\n{\"tar -xf a.tar -C dir\"},\n", ACMet},
		{"literal text present", "unzip -d", `{"unzip -d dir a.zip"},`,
			"package g\n{\"unzip -d dir a.zip\"},\n", ACMet},
		{"command without the flag", "unzip -d", `{"unzip a.zip"},`,
			"package g\n{\"unzip a.zip\"},\n", ACUnmet},
		{"command and flag on different lines", "unzip -d", `{"unzip a.zip"},`,
			"package g\n{\"unzip a.zip\"},\n{\"cp -d x y\"},\n", ACUnmet},
		{"flag before the command", "unzip -d", `{"-d x unzip"},`,
			"package g\n{\"-d x unzip\"},\n", ACUnmet},
		{"glued flag is another flag", "unzip -d", `{"unzip -od dir a.zip"},`,
			"package g\n{\"unzip -od dir a.zip\"},\n", ACUnmet},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			read := memDiff(diffFor(tc.added), map[string]string{"guard_test.go": tc.content})
			text := "`guard_test.go` denies `" + tc.span + "`."
			if tc.name == "line already on the branch" {
				text = "`guard_test.go` adds `var other = 1` and keeps `" + tc.span + "`."
			}
			got, ok := VerifyACAgainstDiff(text, nil, read, ACTestState{})
			if !ok || got.Status != tc.want {
				t.Errorf("got %+v ok=%v, want %v", got, ok, tc.want)
			}
		})
	}
}
