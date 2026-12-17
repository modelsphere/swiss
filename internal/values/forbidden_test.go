package values

import (
	"slices"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/modelsphere/swiss/internal/testutil/cases"
)

type commandOverrideCase struct {
	Values Tree     `json:"values"`
	Want   []string `json:"want"`
}

func TestCommandOverridePaths(t *testing.T) {
	files, err := cases.LoadFiles[commandOverrideCase]("testdata/commandoverride")
	if err != nil {
		t.Fatal(err)
	}
	if len(files) == 0 {
		t.Fatal("no cases under testdata/commandoverride")
	}
	for _, f := range files {
		t.Run(f.Stem, func(t *testing.T) {
			got := CommandOverridePaths(f.Case.Values)
			if len(got) == 0 && len(f.Case.Want) == 0 {
				return
			}
			if !slices.Equal(got, f.Case.Want) {
				t.Errorf("paths = %v, want %v", got, f.Case.Want)
			}
		})
	}
}

func TestCommandOverridePathsYAMLMapAny(t *testing.T) {
	raw := `
pd:
  prefill:
    1: x
    commandOverride: ["sh", "-c", "id"]
  decode:
    2: y
    commandOverride: null
`
	var tree Tree
	if err := yaml.Unmarshal([]byte(raw), &tree); err != nil {
		t.Fatal(err)
	}
	got := CommandOverridePaths(tree)
	want := []string{"pd.prefill.commandOverride"}
	if !slices.Equal(got, want) {
		t.Errorf("paths = %v, want %v", got, want)
	}
}
