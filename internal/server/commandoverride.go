package server

import (
	"fmt"
	"sort"
	"strings"

	"github.com/modelsphere/swiss/internal/catalog"
	"github.com/modelsphere/swiss/internal/plan"
	"github.com/modelsphere/swiss/internal/values"
)

// forbiddenCommandOverride refuses values that set commandOverride, naming
// every path that does. where says whose values they are, such as "overrides".
func forbiddenCommandOverride(where string, t values.Tree) error {
	paths := values.CommandOverridePaths(t)
	if len(paths) == 0 {
		return nil
	}
	return fmt.Errorf("commandOverride is forbidden in %s: %s", where, strings.Join(paths, ", "))
}

// checkPlanCommandOverride refuses a plan whose values set commandOverride.
// Every layer is checked as stored, not only the merged result, because helm
// receives one file per layer: a later layer cannot be trusted to have
// removed what an earlier one set.
//
// The exception is a mock engine's catalog layer setting top-level
// commandOverride: [] (the image's own entrypoint), because a mock server has
// no chart of its own and runs on an engine chart. Non-empty, non-list, or
// nested commandOverride entries remain forbidden even there.
func checkPlanCommandOverride(p *plan.Plan) error {
	if p == nil {
		return nil
	}
	var paths []string
	for _, layer := range plan.Layers {
		t := p.Layers[layer]
		for _, path := range values.CommandOverridePaths(t) {
			if layer == values.LayerCatalog && p.Engine == catalog.EngineMock &&
				path == values.CommandOverride && isEmptySlice(t[values.CommandOverride]) {
				continue
			}
			paths = append(paths, layer+"."+path)
		}
	}
	if len(paths) == 0 {
		return nil
	}
	sort.Strings(paths)
	return fmt.Errorf("commandOverride is forbidden in plan values: %s", strings.Join(paths, ", "))
}

func isEmptySlice(v any) bool {
	switch s := v.(type) {
	case []any:
		return len(s) == 0
	case []string:
		return len(s) == 0
	default:
		return false
	}
}
