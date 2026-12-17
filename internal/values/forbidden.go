package values

import (
	"fmt"
	"sort"
	"strings"
)

// CommandOverride is the chart key that replaces the container's command line.
// Whoever sets it runs whatever they like in the pod, so the API refuses it in
// values a caller supplies.
const CommandOverride = "commandOverride"

// CommandOverridePaths lists, in order, every path in t whose key is
// commandOverride with a non-nil value, wherever it sits: in nested maps
// (including map[any]any decoded by yaml.v3 when a map has a non-string
// sibling key), in maps inside lists, or spelled as a dotted key such as
// pd.prefill.commandOverride. A nil (YAML null) value clears the key in Helm
// rather than overriding the command, so it is allowed. A key that only
// resembles it, such as commandOverrideNote, is not one.
func CommandOverridePaths(t Tree) []string {
	var out []string
	walkForbidden(map[string]any(t), "", &out)
	sort.Strings(out)
	return out
}

func walkForbidden(v any, prefix string, out *[]string) {
	switch n := v.(type) {
	case map[string]any:
		for k, child := range n {
			path := joinPath(prefix, k)
			if child != nil && isCommandOverrideKey(k) {
				*out = append(*out, path)
			}
			walkForbidden(child, path, out)
		}
	case map[any]any:
		for k, child := range n {
			ks := fmt.Sprint(k)
			path := joinPath(prefix, ks)
			if child != nil && isCommandOverrideKey(ks) {
				*out = append(*out, path)
			}
			walkForbidden(child, path, out)
		}
	case Tree:
		walkForbidden(map[string]any(n), prefix, out)
	case []any:
		for i, child := range n {
			walkForbidden(child, fmt.Sprintf("%s[%d]", prefix, i), out)
		}
	case []map[string]any:
		for i, child := range n {
			walkForbidden(child, fmt.Sprintf("%s[%d]", prefix, i), out)
		}
	}
}

func joinPath(prefix, key string) string {
	if prefix == "" {
		return key
	}
	return prefix + "." + key
}

// isCommandOverrideKey matches the key itself and a dotted spelling of a
// nested path ending in it.
func isCommandOverrideKey(k string) bool {
	return k == CommandOverride || strings.HasSuffix(k, "."+CommandOverride)
}
