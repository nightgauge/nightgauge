package okf_test

import (
	"testing"

	"github.com/nightgauge/nightgauge/internal/knowledge/okf"
)

func TestResolveSource(t *testing.T) {
	for _, tc := range []struct {
		name, resource string
		kind           okf.SourceKind
		ref            string
	}{
		{"https url", "https://example.com/a", okf.SourceExternal, "https://example.com/a"},
		{"https url is trimmed", "  https://example.com/a\n", okf.SourceExternal, "https://example.com/a"},
		{"http url", "http://example.com/a", okf.SourceInvalid, "http://example.com/a"},
		{"file url", "file:///etc/hosts", okf.SourceInvalid, "file:///etc/hosts"},
		{"https without a host", "https:///a", okf.SourceInvalid, "https:///a"},
		{"unparseable url", "https://exa mple.com", okf.SourceInvalid, "https://exa mple.com"},
		{"empty", "", okf.SourceInvalid, ""},
		{"blank", "  \t", okf.SourceInvalid, ""},

		{"bundle-absolute", "/features/1-a/PRD.md", okf.SourceEntry, "features/1-a/PRD.md"},
		{"bundle-absolute is cleaned", "/features//x/../1-a/PRD.md", okf.SourceEntry, "features/1-a/PRD.md"},
		{"bundle-absolute cannot escape", "/../../PRD.md", okf.SourceEntry, "PRD.md"},
		{"bundle root", "/", okf.SourceInvalid, "/"},

		{"relative file", "docs/A.md", okf.SourceFile, "docs/A.md"},
		{"relative file is cleaned", "./docs/x/../A.md", okf.SourceFile, "docs/A.md"},
		{"backslashes", `docs\A.md`, okf.SourceFile, "docs/A.md"},
		{"escape", "../other/A.md", okf.SourceFile, "../other/A.md"},

		{"relative entry", ".nightgauge/knowledge/features/1-a/PRD.md", okf.SourceEntry, "features/1-a/PRD.md"},
		{"relative entry is cleaned", "docs/../.nightgauge/knowledge/a.md", okf.SourceEntry, "a.md"},
		{"entry extension in any case", ".nightgauge/knowledge/a.MD", okf.SourceEntry, "a.MD"},
		{"reserved file", ".nightgauge/knowledge/features/index.md", okf.SourceFile, ".nightgauge/knowledge/features/index.md"},
		{"image in the knowledge base", ".nightgauge/knowledge/a.png", okf.SourceFile, ".nightgauge/knowledge/a.png"},
		{"dot-directory", ".nightgauge/knowledge/.cache/a.md", okf.SourceFile, ".nightgauge/knowledge/.cache/a.md"},
		{"nested dot-directory", ".nightgauge/knowledge/x/.cache/a.md", okf.SourceFile, ".nightgauge/knowledge/x/.cache/a.md"},
		{"dot-file is an entry", ".nightgauge/knowledge/x/.a.md", okf.SourceEntry, "x/.a.md"},
		{"sibling of the knowledge root", ".nightgauge/knowledge-old/a.md", okf.SourceFile, ".nightgauge/knowledge-old/a.md"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := okf.ResolveSource(tc.resource)
			if want := (okf.SourceTarget{Kind: tc.kind, Ref: tc.ref}); got != want {
				t.Errorf("ResolveSource(%q) = %+v, want %+v", tc.resource, got, want)
			}
		})
	}
}
