package modelkey

import (
	"strings"
	"testing"
)

func TestEncodingGoldens(t *testing.T) {
	for _, tc := range []struct{ path, want string }{
		{"Qwen/Qwen2.5-72B-Instruct", "Qwen-Qwen2.5-72B-Instruct-1a67e1af"},
		{strings.Repeat("deepseek-v4-very-long-model-name-", 4), "deepseek-v4-very-long-model-name-deepseek-v4-very-long-a9323947"},
		{"///中文模型///", "m-75bb80b9"},
	} {
		if got := Encode(tc.path); got != tc.want {
			t.Errorf("Encode(%q) = %q, want %q", tc.path, got, tc.want)
		}
	}
	key, rel, root, ok := FromLocalPath("/models/nested/qwen", []string{"/models", "/models/nested"})
	if !ok || key != "qwen" || rel != "qwen" || root != "/models/nested" {
		t.Fatalf("longest root: %q %q %q %v", key, rel, root, ok)
	}
	for _, path := range []string{"/models", "/models-other/qwen", "/models/../outside/qwen"} {
		if _, _, _, ok := FromLocalPath(path, []string{"/models"}); ok {
			t.Errorf("unexpected mapping for %s", path)
		}
	}
}
