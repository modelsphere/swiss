package values

import (
	"slices"
	"testing"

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
