package customfields

import (
	"context"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/nightgauge/nightgauge/internal/config"
)

func field(name, prefix, typ string, mappings map[string]string) config.CustomFieldConfig {
	return config.CustomFieldConfig{Name: name, FieldID: "PVTF_" + name, LabelPrefix: prefix, Type: typ, Mappings: mappings}
}

func TestValidate(t *testing.T) {
	for _, tc := range []struct {
		name    string
		fields  []config.CustomFieldConfig
		wantErr string
	}{
		{"empty list", nil, ""},
		{"valid", []config.CustomFieldConfig{
			field("Component", "component", TypeSingleSelect, nil),
			field("Team", "team:", TypeText, nil),
			field("Points", "points", TypeNumber, nil),
		}, ""},
		{"empty name", []config.CustomFieldConfig{field("", "component", TypeText, nil)}, "name is required"},
		{"empty field_id", []config.CustomFieldConfig{{Name: "C", LabelPrefix: "c", Type: TypeText}}, "field_id is required"},
		{"empty prefix", []config.CustomFieldConfig{field("C", " : ", TypeText, nil)}, "label_prefix is required"},
		{"colon inside prefix", []config.CustomFieldConfig{field("C", "a:b", TypeText, nil)}, "must not contain ':'"},
		{"unknown type", []config.CustomFieldConfig{field("C", "c", "date", nil)}, `type "date"`},
		{"reserved prefix", []config.CustomFieldConfig{field("P", "Priority", TypeText, nil)}, "reserved"},
		{"duplicate prefix, case-insensitive", []config.CustomFieldConfig{
			field("A", "component", TypeText, nil),
			field("B", "Component:", TypeText, nil),
		}, `already mapped by "A"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := Validate(tc.fields)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("Validate: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("Validate = %v, want an error containing %q", err, tc.wantErr)
			}
		})
	}
}

func TestResolve(t *testing.T) {
	fields := []config.CustomFieldConfig{
		field("Component", "component", TypeSingleSelect, map[string]string{"frontend": "Frontend", "API": "Api"}),
		field("Team", "team:", TypeText, nil),
		field("Points", "points", TypeNumber, map[string]string{"xl": "8"}),
	}
	for _, tc := range []struct {
		name         string
		labels       []string
		want         []Assignment
		wantWarnings []string
	}{
		{"no labels", nil, nil, nil},
		{"unrelated and bare labels", []string{"type:bug", "component", "component:"}, nil, nil},
		{"mapped single_select", []string{"component:frontend"},
			[]Assignment{{Field: "Component", Type: TypeSingleSelect, Value: "Frontend", Label: "component:frontend"}}, nil},
		{"unmapped suffix falls back to itself", []string{"component:infra"},
			[]Assignment{{Field: "Component", Type: TypeSingleSelect, Value: "infra", Label: "component:infra"}}, nil},
		{"prefix and mapping key match case-insensitively", []string{"Component:api"},
			[]Assignment{{Field: "Component", Type: TypeSingleSelect, Value: "Api", Label: "Component:api"}}, nil},
		{"text passes through", []string{"team:Platform Core"},
			[]Assignment{{Field: "Team", Type: TypeText, Value: "Platform Core", Label: "team:Platform Core"}}, nil},
		{"number parses and maps", []string{"points:3", "points:xl"},
			[]Assignment{{Field: "Points", Type: TypeNumber, Value: "3", Label: "points:3"}},
			[]string{`labels points:3, points:xl all match`}},
		{"number mapping applies", []string{"points:xl"},
			[]Assignment{{Field: "Points", Type: TypeNumber, Value: "8", Label: "points:xl"}}, nil},
		{"non-number is skipped with a warning", []string{"points:lots"}, nil,
			[]string{`"lots", which is not a number`}},
		{"lexically first label wins, in config order", []string{"team:zeta", "component:frontend", "team:alpha"},
			[]Assignment{
				{Field: "Component", Type: TypeSingleSelect, Value: "Frontend", Label: "component:frontend"},
				{Field: "Team", Type: TypeText, Value: "alpha", Label: "team:alpha"},
			},
			[]string{`using "team:alpha"`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, warnings := Resolve(fields, tc.labels)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("Resolve = %+v, want %+v", got, tc.want)
			}
			if len(warnings) != len(tc.wantWarnings) {
				t.Fatalf("warnings = %q, want %d containing %q", warnings, len(tc.wantWarnings), tc.wantWarnings)
			}
			for i, w := range tc.wantWarnings {
				if !strings.Contains(warnings[i], w) {
					t.Fatalf("warning %d = %q, want it to contain %q", i, warnings[i], w)
				}
			}
		})
	}
}

// recordingWriter records each field write as "<kind> <field>=<value>".
type recordingWriter struct{ writes []string }

func (w *recordingWriter) SetSingleSelectField(_ context.Context, _, field, option string) error {
	w.writes = append(w.writes, "select "+field+"="+option)
	return nil
}

func (w *recordingWriter) SetTextField(_ context.Context, _, field, value string) error {
	w.writes = append(w.writes, "text "+field+"="+value)
	return nil
}

func (w *recordingWriter) SetNumberField(_ context.Context, _, field string, value float64) error {
	w.writes = append(w.writes, "number "+field+"="+strconv.FormatFloat(value, 'f', -1, 64))
	return nil
}

func (w *recordingWriter) ClearField(_ context.Context, _, field string) error {
	w.writes = append(w.writes, "clear "+field)
	return nil
}

// TestUnlabeled: a field is unlabeled when no label matches its prefix with a
// non-empty suffix, under the same rule Resolve applies (#4079).
func TestUnlabeled(t *testing.T) {
	fields := []config.CustomFieldConfig{
		field("Component", "component", TypeSingleSelect, nil),
		field("Team", "team:", TypeText, nil),
		field("Points", "points", TypeNumber, nil),
	}
	for _, tc := range []struct {
		name   string
		labels []string
		want   []string
	}{
		{"no labels", nil, []string{"Component", "Team", "Points"}},
		{"matching label", []string{"component:frontend"}, []string{"Team", "Points"}},
		{"case-folded prefix", []string{"COMPONENT:x", "Team:core"}, []string{"Points"}},
		{"trailing-colon prefix matches", []string{"team:core"}, []string{"Component", "Points"}},
		{"empty suffix counts as unlabeled", []string{"component:", "component: ", "team"}, []string{"Component", "Team", "Points"}},
		{"unusable number value still matches", []string{"points:lots"}, []string{"Component", "Team"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got []string
			for _, f := range Unlabeled(fields, tc.labels) {
				got = append(got, f.Name)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("Unlabeled(%q) = %q, want %q", tc.labels, got, tc.want)
			}
		})
	}
}

func TestApply(t *testing.T) {
	ctx := context.Background()
	w := &recordingWriter{}
	for _, a := range []Assignment{
		{Field: "Component", Type: TypeSingleSelect, Value: "Frontend"},
		{Field: "Team", Type: TypeText, Value: "Core"},
		{Field: "Points", Type: TypeNumber, Value: "2.5"},
	} {
		if err := Apply(ctx, w, "PVTI_1", a); err != nil {
			t.Fatalf("Apply(%+v): %v", a, err)
		}
	}
	want := []string{"select Component=Frontend", "text Team=Core", "number Points=2.5"}
	if !reflect.DeepEqual(w.writes, want) {
		t.Fatalf("writes = %q, want %q", w.writes, want)
	}
	if err := Apply(ctx, w, "PVTI_1", Assignment{Field: "Points", Type: TypeNumber, Value: "x"}); err == nil {
		t.Fatal("non-number value: want an error")
	}
	if err := Apply(ctx, w, "PVTI_1", Assignment{Field: "When", Type: "date", Value: "x"}); err == nil ||
		!strings.Contains(err.Error(), "unknown custom field type") {
		t.Fatalf("unknown type: err = %v", err)
	}
	if len(w.writes) != 3 {
		t.Fatalf("a refused assignment was written: %q", w.writes)
	}
}
