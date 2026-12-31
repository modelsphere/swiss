package plan

import (
	"encoding/json"
	"testing"

	"github.com/modelsphere/swiss/internal/values"
)

func layered() *Plan {
	return &Plan{
		APIVersion: APIVersion,
		Release:    Release{Name: "r", Namespace: "ns"},
		Chart:      ChartRef{Name: "sglang", Version: "0.8.0"},
		Layers: map[string]values.Tree{
			"catalog": {"extraArgs": []any{"--tp-size=8"}, "model": values.Tree{"mountPath": "/model"}},
			"site":    {"image": values.Tree{"repository": "ghcr.io/x"}},
			"form":    {"replicaCount": 2},
		},
	}
}

// The layers are disjoint, so their union is what helm receives -- and it does
// not depend on merge order, which is what makes storing the composed document
// alongside them unnecessary rather than merely redundant.
func TestValuesIsTheUnionOfTheLayers(t *testing.T) {
	v := layered().Values()
	if got, _ := values.Get(v, "replicaCount"); got != 2 {
		t.Errorf("form layer missing: %v", v)
	}
	if got, _ := values.Get(v, "model.mountPath"); got != "/model" {
		t.Errorf("catalog layer missing: %v", v)
	}
	if got, _ := values.Get(v, "image.repository"); got != "ghcr.io/x" {
		t.Errorf("site layer missing: %v", v)
	}
}

// Which layer set a path is the document it is in, which is exactly what a
// stored provenance map said.
func TestLayerOfReplacesProvenance(t *testing.T) {
	p := layered()
	for path, want := range map[string]string{
		"replicaCount":     "form",
		"model.mountPath":  "catalog",
		"image.repository": "site",
		"nothing.here":     "",
	} {
		if got := p.LayerOf(path); got != want {
			t.Errorf("LayerOf(%q) = %q, want %q", path, got, want)
		}
	}
}

// The stored document carries the layers and nothing derived from them: not the
// composed values, not a provenance map, and not a second copy of the form's or
// the editor's input -- those are two of the layers.
func TestStoredPlanCarriesNeitherValuesNorProvenance(t *testing.T) {
	doc, err := layered().YAML()
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(mustJSON(t, doc), &out); err != nil {
		t.Fatal(err)
	}
	for _, gone := range []string{"values", "provenance", "overrides", "edits"} {
		if _, present := out[gone]; present {
			t.Errorf("%q is derived and must not be stored", gone)
		}
	}
	if _, present := out["layers"]; !present {
		t.Error("layers must be stored")
	}
}

func mustJSON(t *testing.T, yamlDoc []byte) []byte {
	t.Helper()
	p, err := ParseYAML(yamlDoc)
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// The point of storing the real documents: a path several layers set keeps
// every value, and the order says which one applies. The old shape stored the
// merge result split by winner, so a form value an edit overrode was simply
// gone.
func TestOverriddenValuesSurviveInTheirOwnLayer(t *testing.T) {
	p := &Plan{
		APIVersion: APIVersion,
		Release:    Release{Name: "r", Namespace: "ns"},
		Chart:      ChartRef{Name: "sglang", Version: "0.8.0"},
		Layers: map[string]values.Tree{
			"catalog": {"replicaCount": 1},
			"form":    {"replicaCount": 2},
			"edit":    {"replicaCount": 5},
		},
	}
	if got, _ := values.Get(p.Values(), "replicaCount"); got != 5 {
		t.Fatalf("last writer must win: %v", got)
	}
	if got := p.LayerOf("replicaCount"); got != "edit" {
		t.Errorf("LayerOf must name the winner, got %q", got)
	}
	// And what the losers asked for is still on record.
	for layer, want := range map[string]any{"catalog": 1, "form": 2} {
		if got, _ := values.Get(p.Layers[layer], "replicaCount"); got != want {
			t.Errorf("%s layer lost its value: %v", layer, got)
		}
	}
}

// An absent autoscale layer must not change the hash. Values merges only
// layers the plan actually has, so naming the layer in Layers is not a value.
func TestHashIgnoresAbsentAutoscaleLayer(t *testing.T) {
	p := testPlan()
	if err := p.ComputeHash(); err != nil {
		t.Fatal(err)
	}
	before := []string{values.LayerDefaults, values.LayerCatalog, values.LayerSite, values.LayerDerived, values.LayerForm, values.LayerEdit}
	merged := values.Tree{}
	for _, layer := range before {
		if tree, ok := p.Layers[layer]; ok {
			values.Merge(merged, tree, layer, nil)
		}
	}
	if canonicalTree(p.Values()) != canonicalTree(merged) {
		t.Fatalf("values\n got %s\nwant %s", canonicalTree(p.Values()), canonicalTree(merged))
	}

	other := testPlan()
	if err := other.ComputeHash(); err != nil {
		t.Fatal(err)
	}
	if p.Hash != other.Hash {
		t.Fatal("two plans without the layer hashed differently")
	}

	scaled := testPlan()
	scaled.Layers[values.LayerAutoscale] = values.Tree{"replicaCount": 4}
	if err := scaled.ComputeHash(); err != nil {
		t.Fatal(err)
	}
	if scaled.Hash == p.Hash {
		t.Fatal("autoscale replicaCount must change the hash")
	}
	if got := scaled.LayerOf("replicaCount"); got != values.LayerAutoscale {
		t.Fatalf("LayerOf = %q, want autoscale", got)
	}
	if got, _ := values.Get(scaled.Values(), "replicaCount"); got != 4 {
		t.Fatalf("autoscale must win: %v", got)
	}
}

func TestUnknownLayersPreserveOrderAndFilesRoundTrip(t *testing.T) {
	p := layered()
	p.Layers["external-base"] = values.Tree{"extra": "from-base", "replicaCount": 9}
	p.Layers["policy-override"] = values.Tree{"replicaCount": 12, "scaler": map[string]any{"enabled": false}}
	p.LayerOrder = []string{
		values.LayerCatalog, "external-base", values.LayerSite,
		values.LayerForm, "policy-override",
	}
	if err := p.ComputeHash(); err != nil {
		t.Fatal(err)
	}
	if got, _ := values.Get(p.Values(), "replicaCount"); got != 12 {
		t.Fatalf("last unknown layer must win: got %v", got)
	}
	if got, _ := values.Get(p.Values(), "extra"); got != "from-base" {
		t.Fatalf("earlier unknown layer lost value: got %v", got)
	}
	if got := p.LayerOf("replicaCount"); got != "policy-override" {
		t.Fatalf("LayerOf = %q, want policy-override", got)
	}
	files, err := p.Files("")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := files["policy-override.yaml"]; !ok {
		t.Fatalf("missing policy-override.yaml in files: %v", files)
	}
	files["status.yaml"] = "phase: applied\nrevision: 1\n"
	back, err := FromFiles(files)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := back.Layers["status"]; ok {
		t.Fatalf("FromFiles loaded status.yaml as a layer: %v", back.Layers)
	}
	if err := back.VerifyHash(); err != nil {
		t.Fatalf("FromFiles hash mismatch: %v", err)
	}
	wantFiles := []string{"catalog.yaml", "external-base.yaml", "site.yaml", "form.yaml", "policy-override.yaml"}
	gotFiles := back.ValuesFiles()
	if len(gotFiles) != len(wantFiles) {
		t.Fatalf("ValuesFiles = %v, want %v", gotFiles, wantFiles)
	}
	for i := range wantFiles {
		if gotFiles[i] != wantFiles[i] {
			t.Fatalf("ValuesFiles[%d] = %q, want %q (full: %v)", i, gotFiles[i], wantFiles[i], gotFiles)
		}
	}
}

func TestFromFilesIgnoresSidecarYAMLFiles(t *testing.T) {
	t.Run("canonical swiss plan ignores sidecars", func(t *testing.T) {
		p := layered()
		if err := p.ComputeHash(); err != nil {
			t.Fatal(err)
		}
		files, err := p.Files("")
		if err != nil {
			t.Fatal(err)
		}
		files["status.yaml"] = "phase: applied\nrevision: 1\n"
		files["note.yaml"] = "message: sidecar\n"
		back, err := FromFiles(files)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := back.Layers["status"]; ok {
			t.Fatalf("status.yaml loaded as layer: %v", back.Layers)
		}
		if _, ok := back.Layers["note"]; ok {
			t.Fatalf("note.yaml loaded as layer: %v", back.Layers)
		}
		if back.LayerOrder != nil {
			t.Fatalf("canonical plan should keep LayerOrder nil, got %v", back.LayerOrder)
		}
		if err := back.VerifyHash(); err != nil {
			t.Fatalf("FromFiles hash mismatch: %v", err)
		}
	})

	t.Run("explicit layerOrder ignores sidecars", func(t *testing.T) {
		p := layered()
		p.Layers["third-party"] = values.Tree{"extra": "kept"}
		p.LayerOrder = append(append([]string(nil), Layers...), "third-party")
		if err := p.ComputeHash(); err != nil {
			t.Fatal(err)
		}
		files, err := p.Files("")
		if err != nil {
			t.Fatal(err)
		}
		files["status.yaml"] = "phase: applied\nrevision: 1\n"
		back, err := FromFiles(files)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := back.Layers["status"]; ok {
			t.Fatalf("status.yaml loaded as layer: %v", back.Layers)
		}
		if got, _ := values.Get(back.Values(), "extra"); got != "kept" {
			t.Fatalf("third-party layer lost value: got %v", got)
		}
		if err := back.VerifyHash(); err != nil {
			t.Fatalf("FromFiles hash mismatch: %v", err)
		}
	})
}

func canonicalTree(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return err.Error()
	}
	return string(b)
}
