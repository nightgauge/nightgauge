package knowledge

import (
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/nightgauge/nightgauge/internal/capabilities"
	"github.com/nightgauge/nightgauge/internal/knowledge/okf"
)

// Conformance violation reasons for the optional `ng:` block. Each names the
// offending key in ConformanceViolation.Key.
const (
	// ReasonNGRecordedTime is an authored recorded_from or recorded_to, at the
	// top level or inside `ng:`. Recorded times are derived, never written.
	ReasonNGRecordedTime = "ng_recorded_time"
	// ReasonNGUnknownValue is a memory_type, classification or lifecycle outside
	// the values the contract lists.
	ReasonNGUnknownValue = "ng_unknown_value"
	// ReasonNGInvalidScope is a scope that is not a slash path.
	ReasonNGInvalidScope = "ng_invalid_scope"
	// ReasonNGInvalidTime is a valid_from or valid_to that is not RFC 3339.
	ReasonNGInvalidTime = "ng_invalid_time"
	// ReasonNGInvertedValidity is a valid_to before valid_from.
	ReasonNGInvertedValidity = "ng_inverted_validity"
	// ReasonNGLifecycleStatusMismatch is a stored lifecycle that maps to another status
	// than the entry's effective one.
	ReasonNGLifecycleStatusMismatch = "ng_lifecycle_status_mismatch"
	// ReasonNGUnknownCapability is a capability the workspace's
	// capabilities.yaml does not define, or one that cannot be checked because
	// that file does not load.
	ReasonNGUnknownCapability = "ng_unknown_capability"
)

// recordedTimeKeys are the derived times no entry may author.
var recordedTimeKeys = []string{"recorded_from", "recorded_to"}

// rfc3339Form is the shape of an RFC 3339 time; time.Parse checks the ranges.
var rfc3339Form = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d+)?(Z|[+-]\d{2}:\d{2})$`)

// ngReporter records one violation of key; the detail starts with the key.
type ngReporter func(reason, key, format string, args ...interface{})

// ngViolations checks one entry's memory metadata, in a fixed order.
func ngViolations(rel string, block *FrontmatterBlock, caps *capabilityLookup) []ConformanceViolation {
	var out []ConformanceViolation
	report := func(reason, key, format string, args ...interface{}) {
		out = append(out, ConformanceViolation{
			Path:   rel,
			Reason: reason,
			Key:    key,
			Detail: key + " " + fmt.Sprintf(format, args...),
		})
	}

	ng := block.NG
	reportRecordedTimes(block.Raw, "", report)
	if ng == nil {
		return out
	}
	reportRecordedTimes(ng.Raw, "ng.", report)

	for _, f := range []struct {
		key, value string
		allowed    []string
	}{
		{"memory_type", ng.MemoryType, okf.MemoryTypes()},
		{"classification", ng.Classification, okf.Classifications()},
		{"lifecycle", ng.Lifecycle, okf.Lifecycles()},
	} {
		if ng.Authored(f.key) && !slices.Contains(f.allowed, f.value) {
			report(ReasonNGUnknownValue, "ng."+f.key, "is %q, want one of %s",
				f.value, strings.Join(f.allowed, ", "))
		}
	}

	if ng.Scope != "" && !okf.ValidScope(ng.Scope) {
		report(ReasonNGInvalidScope, "ng.scope",
			"is %q, want segments joined by / with none empty, . or ..", ng.Scope)
	}

	from, fromOK := checkNGTime(ng, "valid_from", ng.ValidFrom, report)
	to, toOK := checkNGTime(ng, "valid_to", ng.ValidTo, report)
	if fromOK && toOK && to.Before(from) {
		report(ReasonNGInvertedValidity, "ng.valid_to", "%s is before ng.valid_from %s",
			ng.ValidTo, ng.ValidFrom)
	}

	// An unknown lifecycle maps to nothing and is already reported above.
	if want, ok := okf.StatusForLifecycle(ng.Lifecycle); ok && want != block.EffectiveStatus() {
		report(ReasonNGLifecycleStatusMismatch, "ng.lifecycle",
			"%q requires status %q, but the entry's status is %q",
			ng.Lifecycle, want, block.EffectiveStatus())
	}

	if ng.Capability != "" {
		if problem := caps.check(ng.Capability); problem != "" {
			report(ReasonNGUnknownCapability, "ng.capability", "%s", problem)
		}
	}
	return out
}

// reportRecordedTimes reports each derived time among keys. Presence is the
// violation, whatever the value: null counts.
func reportRecordedTimes(keys map[string]interface{}, prefix string, report ngReporter) {
	for _, key := range recordedTimeKeys {
		if _, ok := keys[key]; ok {
			report(ReasonNGRecordedTime, prefix+key, "is derived and must not be authored")
		}
	}
}

// checkNGTime parses an authored validity time, reporting one that is not
// RFC 3339. ok is false when there is no usable time.
func checkNGTime(ng *NGBlock, key, value string, report ngReporter) (t time.Time, ok bool) {
	if !ng.Authored(key) {
		return t, false
	}
	// The form is checked separately: time.Parse accepts some that RFC 3339 does
	// not, such as a one-digit hour or a comma before the fraction.
	t, err := time.Parse(time.RFC3339, value)
	if err != nil || !rfc3339Form.MatchString(value) {
		report(ReasonNGInvalidTime, "ng."+key,
			"is %q, want an RFC 3339 time such as 2027-01-01T00:00:00Z", value)
		return time.Time{}, false
	}
	return t, true
}

// capabilityLookup answers whether a capability id is defined, loading the
// workspace's registry on the first question so a base that names no capability
// never reads it.
type capabilityLookup struct {
	workspaceRoot string

	loaded  bool
	reg     *capabilities.Registry
	loadErr string
}

// check returns why id is not acceptable, or "" when it is defined or the
// workspace has no registry.
//
// A registry that exists and does not load is a problem with the entry rather
// than an error: the pre-merge gate ignores errors from the conformance check,
// so returning one would switch the gate off.
func (c *capabilityLookup) check(id string) string {
	if !c.loaded {
		c.loaded = true
		c.load()
	}
	if c.loadErr != "" {
		return fmt.Sprintf("%q cannot be checked: %s", id, c.loadErr)
	}
	if c.reg == nil {
		return ""
	}
	if _, ok := c.reg.ByID(id); !ok {
		return fmt.Sprintf("%q is not defined in %s", id, capabilities.FileName)
	}
	return ""
}

func (c *capabilityLookup) load() {
	if c.workspaceRoot == "" {
		return
	}
	path := filepath.Join(c.workspaceRoot, capabilities.FileName)
	reg, err := capabilities.Load(path)
	switch {
	case err == nil:
		c.reg = reg
	case !errors.Is(err, fs.ErrNotExist):
		// Keep the local filesystem layout out of PR bodies and logs.
		c.loadErr = strings.ReplaceAll(err.Error(), path, capabilities.FileName)
	}
}
