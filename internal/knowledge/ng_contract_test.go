package knowledge_test

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"github.com/nightgauge/nightgauge/internal/knowledge"
	"github.com/nightgauge/nightgauge/internal/knowledge/okf"
)

// ngContract is testdata/ng/contract.json, which the TypeScript schema's test
// (knowledgeNgContract.test.ts) reads too. A key or value added to one side
// fails that side's test until the contract has it, and then the other side's.
type ngContract struct {
	Keys   []string            `json:"keys"`
	Values map[string][]string `json:"values"`
	Cases  []struct {
		File    string                 `json:"file"`
		NG      map[string]interface{} `json:"ng"`
		Unknown map[string]interface{} `json:"unknown"`
	} `json:"cases"`
	Invalid []struct {
		Key   string `json:"key"`
		Value string `json:"value"`
	} `json:"invalid"`
}

func loadNGContract(t *testing.T) ngContract {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "ng", "contract.json"))
	if err != nil {
		t.Fatal(err)
	}
	var c ngContract
	if err := json.Unmarshal(data, &c); err != nil {
		t.Fatal(err)
	}
	if len(c.Keys) == 0 || len(c.Cases) == 0 || len(c.Invalid) == 0 {
		t.Fatal("contract.json has no keys, cases or invalid values")
	}
	return c
}

// ngFields returns the block's authored fields by YAML key.
func ngFields(ng okf.NGBlock) map[string]reflect.Value {
	out := map[string]reflect.Value{}
	v := reflect.ValueOf(ng)
	for i := 0; i < v.NumField(); i++ {
		f := v.Type().Field(i)
		if key := f.Tag.Get("yaml"); f.IsExported() && key != "-" {
			out[key] = v.Field(i)
		}
	}
	return out
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

func TestNGContract_KeysAndValues(t *testing.T) {
	c := loadNGContract(t)

	want := slices.Sorted(slices.Values(c.Keys))
	if got := sortedKeys(ngFields(okf.NGBlock{})); !slices.Equal(got, want) {
		t.Errorf("okf.NGBlock keys = %v, contract keys = %v", got, want)
	}

	values := map[string][]string{
		"memory_type":    okf.MemoryTypes(),
		"classification": okf.Classifications(),
		"lifecycle":      okf.Lifecycles(),
	}
	if !reflect.DeepEqual(values, c.Values) {
		t.Errorf("allowed values = %v, contract values = %v", values, c.Values)
	}
}

func TestNGContract_Cases(t *testing.T) {
	c := loadNGContract(t)
	wantKeys := slices.Sorted(slices.Values(c.Keys))

	for _, tc := range c.Cases {
		t.Run(tc.File, func(t *testing.T) {
			data, err := os.ReadFile(filepath.Join("testdata", "ng", tc.File))
			if err != nil {
				t.Fatal(err)
			}
			block, err := okf.ParseFrontmatter(string(data))
			if err != nil || block == nil {
				t.Fatalf("block = %v, err = %v", block, err)
			}

			if got := sortedKeys(tc.NG); !slices.Equal(got, wantKeys) {
				t.Fatalf("the case expects keys %v, want all of %v", got, wantKeys)
			}
			ng := block.EffectiveNG()
			got := map[string]interface{}{
				"memory_type":    ng.MemoryType,
				"scope":          ng.Scope,
				"classification": ng.Classification,
				"history_only":   ng.HistoryOnly,
				"valid_from":     timeOrNil(ng.ValidFrom),
				"valid_to":       timeOrNil(ng.ValidTo),
				"supersedes":     jsonList(ng.Supersedes),
				"capability":     ng.Capability,
				"lifecycle":      ng.Lifecycle,
			}
			if !reflect.DeepEqual(got, tc.NG) {
				t.Errorf("effective ng = %v\nwant %v", got, tc.NG)
			}

			unknown := map[string]interface{}{}
			if block.NG != nil {
				for k, v := range block.NG.Raw {
					if !slices.Contains(c.Keys, k) {
						unknown[k] = v
					}
				}
			}
			if len(unknown)+len(tc.Unknown) > 0 && !reflect.DeepEqual(unknown, tc.Unknown) {
				t.Errorf("unknown keys = %v, want %v", unknown, tc.Unknown)
			}

			if tc.File == "every-key.md" {
				if got := sortedKeys(block.NG.Raw); !slices.Equal(got, wantKeys) {
					t.Errorf("authored keys = %v, want %v", got, wantKeys)
				}
				for key, v := range ngFields(*block.NG) {
					if v.IsZero() {
						t.Errorf("ng.%s parsed to its zero value", key)
					}
				}
			}

			workspace := t.TempDir()
			root := filepath.Join(workspace, "kb")
			writeEntry(t, root, "architecture/a.md", string(data))
			res, err := knowledge.ValidateConformance(root, workspace)
			if err != nil {
				t.Fatal(err)
			}
			if !res.Valid {
				t.Errorf("violations = %+v, want none", res.Violations)
			}
		})
	}
}

func TestNGContract_InvalidValues(t *testing.T) {
	for _, tc := range loadNGContract(t).Invalid {
		t.Run(fmt.Sprintf("%s=%q", tc.Key, tc.Value), func(t *testing.T) {
			res := conformance(t, fmt.Sprintf("ng:\n  %s: %q\n", tc.Key, tc.Value), "")
			if len(res.Violations) != 1 ||
				res.Violations[0].Reason != knowledge.ReasonNGUnknownValue ||
				res.Violations[0].Key != "ng."+tc.Key {
				t.Errorf("violations = %+v, want one %s for ng.%s",
					res.Violations, knowledge.ReasonNGUnknownValue, tc.Key)
			}
		})
	}
}

// timeOrNil and jsonList give a value the form it has in contract.json.
func timeOrNil(s string) interface{} {
	if s == "" {
		return nil
	}
	return s
}

func jsonList(items []string) []interface{} {
	out := make([]interface{}, len(items))
	for i, s := range items {
		out[i] = s
	}
	return out
}
