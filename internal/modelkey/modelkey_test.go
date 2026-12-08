package modelkey

import (
	"strings"
	"testing"
)

func TestEncode(t *testing.T) {
	tests := []struct {
		name      string
		in        string
		wantExact string
	}{
		{name: "simple", in: "qwen32", wantExact: "qwen32"},
		{name: "hyphen and dots", in: "glm-5.3-flash", wantExact: "glm-5.3-flash"},
		{name: "mixed case", in: "Qwen2.5-72B-Instruct", wantExact: "Qwen2.5-72B-Instruct"},
		{name: "leading slash trimmed", in: "/ds-flash/", wantExact: "ds-flash"},
		{name: "empty", in: "", wantExact: ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := Encode(tc.in)
			if got != tc.wantExact {
				t.Fatalf("Encode(%q) = %q, want %q", tc.in, got, tc.wantExact)
			}
			if tc.wantExact != "" && !IsValidLabelName(got) {
				t.Fatalf("Encode(%q) produced invalid label name %q", tc.in, got)
			}
		})
	}
}

func TestEncodeFallbackAndCollisionResistance(t *testing.T) {
	a := Encode("Qwen/Qwen2.5-72B-Instruct")
	b := Encode("Qwen/Qwen2.5-72B-Instruct")
	c := Encode("Qwen-Qwen2.5-72B-Instruct")

	if a != b {
		t.Fatalf("Encode is not deterministic: %q vs %q", a, b)
	}
	if !IsValidLabelName(a) {
		t.Fatalf("encoded nested path is invalid label name: %q", a)
	}
	if !strings.HasPrefix(a, "Qwen-Qwen2.5-72B-Instruct-") {
		t.Fatalf("unexpected fallback format: %q", a)
	}
	if a == c {
		t.Fatalf("nested path %q collided with flat path %q", a, c)
	}

	longPath := strings.Repeat("deepseek-v4-very-long-model-name-", 4)
	longEncoded := Encode(longPath)
	if len(longEncoded) > MaxNameLength || !IsValidLabelName(longEncoded) {
		t.Fatalf("overlong encoded label invalid: len=%d val=%q", len(longEncoded), longEncoded)
	}

	weird := Encode("///中文模型///")
	if !IsValidLabelName(weird) {
		t.Fatalf("non-ascii path produced invalid label: %q", weird)
	}
}

func TestFromLocalPath(t *testing.T) {
	roots := []string{"/data/model", "/mnt/disk0/models"}

	key, rel, root, ok := FromLocalPath("/data/model/qwen32", roots)
	if !ok || key != "qwen32" || rel != "qwen32" || root != "/data/model" {
		t.Fatalf("got (%q, %q, %q, %v)", key, rel, root, ok)
	}

	key, rel, root, ok = FromLocalPath("/mnt/disk0/models/Qwen/Qwen2.5-72B", roots)
	if !ok || rel != "Qwen/Qwen2.5-72B" || root != "/mnt/disk0/models" || !IsValidLabelName(key) {
		t.Fatalf("got (%q, %q, %q, %v)", key, rel, root, ok)
	}

	if _, _, _, ok := FromLocalPath("/other/path/qwen32", roots); ok {
		t.Fatalf("expected non-matching path to return ok=false")
	}
}

func TestSplitFullKey(t *testing.T) {
	k, ok := SplitFullKey("", "model.modelsphere.dev/qwen32")
	if !ok || k != "qwen32" {
		t.Fatalf("got (%q, %v)", k, ok)
	}
	if _, ok := SplitFullKey("", "nvidia.com/gpu.product"); ok {
		t.Fatalf("foreign label should not match")
	}
}
