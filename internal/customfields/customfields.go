// Package customfields resolves project.custom_fields label → board field
// mappings (#3965). It is deterministic and does no I/O: Validate checks the
// configuration, Resolve turns an issue's labels into field assignments that
// the caller writes to the board.
package customfields

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/nightgauge/nightgauge/internal/config"
)

// Field types accepted in project.custom_fields[].type, matching
// CustomFieldTypeSchema in packages/nightgauge/src/config/schema.ts.
const (
	TypeSingleSelect = "single_select"
	TypeText         = "text"
	TypeNumber       = "number"
)

// Writer writes or clears a named field of a project item;
// *github.ProjectService satisfies it.
type Writer interface {
	SetSingleSelectField(ctx context.Context, itemID, fieldName, optionName string) error
	SetTextField(ctx context.Context, itemID, fieldName, value string) error
	SetNumberField(ctx context.Context, itemID, fieldName string, value float64) error
	ClearField(ctx context.Context, itemID, fieldName string) error
}

// Apply writes a resolved assignment to the item through w, by its type.
func Apply(ctx context.Context, w Writer, itemID string, a Assignment) error {
	switch a.Type {
	case TypeSingleSelect:
		return w.SetSingleSelectField(ctx, itemID, a.Field, a.Value)
	case TypeText:
		return w.SetTextField(ctx, itemID, a.Field, a.Value)
	case TypeNumber:
		n, err := strconv.ParseFloat(a.Value, 64)
		if err != nil {
			return fmt.Errorf("field %q: %w", a.Field, err)
		}
		return w.SetNumberField(ctx, itemID, a.Field, n)
	default:
		return fmt.Errorf("field %q: unknown custom field type %q", a.Field, a.Type)
	}
}

// reservedPrefixes are synced to standard board fields by `project add`
// itself; a custom field must not claim them.
var reservedPrefixes = []string{"priority", "size", "status"}

// Assignment is one board field value derived from a label.
type Assignment struct {
	Field string `json:"field"`
	Type  string `json:"type"`
	Value string `json:"value"`
	Label string `json:"label"`
}

// prefixOf normalizes a configured label_prefix: surrounding space and one
// trailing ":" are dropped ("component:" and "component" are the same prefix).
func prefixOf(f config.CustomFieldConfig) string {
	return strings.TrimSuffix(strings.TrimSpace(f.LabelPrefix), ":")
}

// Validate reports the first problem in fields: an empty name, field_id or
// label_prefix, an unknown type, a reserved prefix, or two fields sharing a
// prefix (compared case-insensitively). A nil or empty list is valid.
func Validate(fields []config.CustomFieldConfig) error {
	seen := map[string]string{}
	for i, f := range fields {
		where := fmt.Sprintf("project.custom_fields[%d]", i)
		if strings.TrimSpace(f.Name) == "" {
			return fmt.Errorf("%s: name is required", where)
		}
		where = fmt.Sprintf("%s (%s)", where, f.Name)
		if strings.TrimSpace(f.FieldID) == "" {
			return fmt.Errorf("%s: field_id is required", where)
		}
		prefix := prefixOf(f)
		if prefix == "" {
			return fmt.Errorf("%s: label_prefix is required", where)
		}
		if strings.Contains(prefix, ":") {
			return fmt.Errorf("%s: label_prefix %q must not contain ':' except as its last character", where, f.LabelPrefix)
		}
		switch f.Type {
		case TypeSingleSelect, TypeText, TypeNumber:
		default:
			return fmt.Errorf("%s: type %q is not one of %s, %s, %s", where, f.Type, TypeSingleSelect, TypeText, TypeNumber)
		}
		key := strings.ToLower(prefix)
		for _, r := range reservedPrefixes {
			if key == r {
				return fmt.Errorf("%s: label_prefix %q is reserved for the standard %s field", where, prefix, r)
			}
		}
		if other, dup := seen[key]; dup {
			return fmt.Errorf("%s: label_prefix %q is already mapped by %q", where, prefix, other)
		}
		seen[key] = f.Name
	}
	return nil
}

// Resolve returns, in configuration order, one assignment per field that a
// label "<prefix>:<suffix>" matches (prefix compared case-insensitively). A
// single_select value is the suffix's mapping (exact key first, then a
// case-insensitive key), else the suffix itself; text maps the same way;
// number maps then parses, and a non-number is skipped with a warning. When
// several labels match one field, the lexically first label wins and the rest
// are reported as warnings ("first" is byte order, so uppercase sorts before
// lowercase). fields must have passed Validate.
func Resolve(fields []config.CustomFieldConfig, labels []string) ([]Assignment, []string) {
	sorted := append([]string(nil), labels...)
	sort.Strings(sorted)
	var out []Assignment
	var warnings []string
	for _, f := range fields {
		prefix := prefixOf(f)
		matched := matching(f, sorted)
		if len(matched) == 0 {
			continue
		}
		if len(matched) > 1 {
			warnings = append(warnings, fmt.Sprintf(
				"custom field %q: labels %s all match prefix %q; using %q",
				f.Name, strings.Join(matched, ", "), prefix, matched[0]))
		}
		label := matched[0]
		_, suffix, _ := strings.Cut(label, ":")
		value := mapValue(f.Mappings, strings.TrimSpace(suffix))
		if f.Type == TypeNumber {
			n, err := strconv.ParseFloat(value, 64)
			if err != nil {
				warnings = append(warnings, fmt.Sprintf(
					"custom field %q: label %q gives %q, which is not a number; field not set",
					f.Name, label, value))
				continue
			}
			value = strconv.FormatFloat(n, 'f', -1, 64)
		}
		out = append(out, Assignment{Field: f.Name, Type: f.Type, Value: value, Label: label})
	}
	return out, warnings
}

// Unlabeled returns, in configuration order, the fields that no label
// matches under Resolve's rule: a label "<prefix>:<suffix>" with a non-empty
// suffix. A re-sync clears these so the board follows the labels (#4079). A
// field whose matching label gives an unusable value (a non-number for a
// number field) is matched, so it is neither returned here nor resolved.
// fields must have passed Validate.
func Unlabeled(fields []config.CustomFieldConfig, labels []string) []config.CustomFieldConfig {
	var out []config.CustomFieldConfig
	for _, f := range fields {
		if len(matching(f, labels)) == 0 {
			out = append(out, f)
		}
	}
	return out
}

// matching returns the labels, in their given order, that match f: prefix
// compared case-insensitively, with a non-empty suffix.
func matching(f config.CustomFieldConfig, labels []string) []string {
	prefix := prefixOf(f)
	var matched []string
	for _, label := range labels {
		p, suffix, ok := strings.Cut(label, ":")
		if !ok || !strings.EqualFold(strings.TrimSpace(p), prefix) || strings.TrimSpace(suffix) == "" {
			continue
		}
		matched = append(matched, label)
	}
	return matched
}

// mapValue looks suffix up in mappings, exact key first, then the lexically
// first case-insensitive key; with no mapping the suffix is the value.
func mapValue(mappings map[string]string, suffix string) string {
	if v, ok := mappings[suffix]; ok {
		return v
	}
	keys := make([]string, 0, len(mappings))
	for k := range mappings {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if strings.EqualFold(k, suffix) {
			return mappings[k]
		}
	}
	return suffix
}
