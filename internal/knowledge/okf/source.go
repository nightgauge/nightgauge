package okf

import (
	"path"
	"strings"
)

// SourceKind is what a `sources[].resource` value points at.
type SourceKind string

const (
	// SourceExternal is an https:// URL, outside the workspace.
	SourceExternal SourceKind = "external"
	// SourceFile is a relative path that is not a knowledge entry. One that
	// escapes the repository is included, and matches no file in it.
	SourceFile SourceKind = "file"
	// SourceEntry is a path in the knowledge base. Every bundle-absolute path is
	// one, because a bundle holds nothing else a source can name; a relative path
	// is one only when it names an entry.
	SourceEntry SourceKind = "entry"
	// SourceInvalid is a value that names no path: an empty one, the bundle root,
	// or a URL that is not https://.
	SourceInvalid SourceKind = "invalid"
)

// SourceTarget is a resolved `sources[].resource` value. Ref depends on Kind:
//
//   - SourceExternal: the URL;
//   - SourceFile: the cleaned repository-relative slash path;
//   - SourceEntry: the entry id, its slash path relative to the knowledge root;
//   - SourceInvalid: the trimmed value as written.
type SourceTarget struct {
	Kind SourceKind
	Ref  string
}

// ResolveSource says what a recorded `sources[].resource` value points at.
//
// It is lexical: it never touches the disk and does not say whether the target
// exists. ValidateSource decides whether a new value may be recorded; this reads
// values already in an entry, which may be hand-written.
func ResolveSource(resource string) SourceTarget {
	resource = strings.TrimSpace(resource)
	invalid := SourceTarget{Kind: SourceInvalid, Ref: resource}

	if strings.Contains(resource, "://") {
		if checkSourceURL(resource) != nil {
			return invalid
		}
		return SourceTarget{Kind: SourceExternal, Ref: resource}
	}
	if resource == "" {
		return invalid
	}

	if strings.HasPrefix(resource, "/") {
		// Bundle-absolute: the bundle root is the knowledge root.
		id := strings.TrimPrefix(path.Clean(resource), "/")
		if id == "" {
			return invalid
		}
		return SourceTarget{Kind: SourceEntry, Ref: id}
	}

	// Not filepath.ToSlash: a value written on Windows must resolve the same way
	// on every machine.
	p := path.Clean(strings.ReplaceAll(resource, `\`, "/"))
	if id, ok := strings.CutPrefix(p, KnowledgeDir+"/"); ok && isEntryID(id) {
		return SourceTarget{Kind: SourceEntry, Ref: id}
	}
	return SourceTarget{Kind: SourceFile, Ref: p}
}

// isEntryID reports whether a path relative to the knowledge root names an
// entry, by the rule knowledge.WalkEntries applies on disk: a non-reserved `.md`
// file outside a dot-directory.
func isEntryID(id string) bool {
	dir, name := path.Split(id)
	if !strings.HasSuffix(strings.ToLower(name), ".md") || IsReservedEntry(name) {
		return false
	}
	return !strings.HasPrefix(dir, ".") && !strings.Contains(dir, "/.")
}
