package compose

import (
	"reflect"
	"strings"
	"testing"

	"github.com/modelsphere/swiss/internal/catalog"
	"github.com/modelsphere/swiss/internal/gpu"
	"github.com/modelsphere/swiss/internal/site"
	"github.com/modelsphere/swiss/internal/values"
)

func testInput() Input {
	return Input{
		Catalog: "https://example.invalid/swiss-catalog",
		Ref:     "0000000000000000000000000000000000000000",
		Resolved: catalog.Resolved{
			Model:      "glm-5.3",
			Source:     catalog.Source{HF: "zai-org/GLM-5.3"},
			ServedName: "glm-5.3",
			Variant: catalog.Variant{
				ID:       "sglang-tp8-b300",
				Engine:   "sglang",
				Chart:    catalog.Chart{Name: "sglang", Version: "0.8.0"},
				Image:    &catalog.Image{Repository: "lmsysorg/sglang", Tag: "v0.5.19"},
				Requires: catalog.Requires{GPUs: 8},
				Values: values.Tree{
					"extraArgs": []any{"--tp-size=8"},
					"model":     map[string]any{"mountPath": "/model"},
				},
			},
		},
		Profile: site.Profile{
			Name:      "prod",
			Namespace: "models",
			Model:     site.ModelPaths{PathTemplate: "/mnt/disk0/models/{{name}}"},
			Registry:  site.Registry{Mirror: "ghcr.io/modelsphere"},
			Cache:     site.Cache{Enabled: true, HostPath: "/mnt/disk0/sglang-cache"},
			Nodes:     site.Nodes{GPUsPerNode: 8, GPUs: &testGPUs},
		},
		Release: "glm-53",
	}
}

// The site's table is the only place a vendor's resource comes from: a vendor
// it does not list is refused, not left to the charts' nvidia default.
func TestVendorTheSiteDoesNotListIsRefused(t *testing.T) {
	in := testInput()
	in.Resolved.Variant.Requires.Vendor = "metax"
	if _, err := Compose(in); err == nil || !strings.Contains(err.Error(), "metax") {
		t.Fatalf("want a refusal naming the vendor, got %v", err)
	}
	in.Profile.Nodes.GPUs = &gpu.Table{{Vendor: "metax", Resource: "metax-tech.com/gpu", LabelKey: "metax-tech.com/gpu.product"}}
	in.ChartVersion = "0.9.29"
	p, err := Compose(in)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := values.Get(p.Values(), "model.gpuResource"); got != "metax-tech.com/gpu" {
		t.Errorf("model.gpuResource = %v, want the site's resource for metax", got)
	}
}

func TestComposeProjectsIdentityFieldsFromTheirSingleSpelling(t *testing.T) {
	p, err := Compose(testInput())
	if err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]any{
		"model.name":       "glm-5.3", // from servedName/name
		"model.gpus":       "8",       // from requires.gpus, as a string
		"model.localPath":  "/mnt/disk0/models/GLM-5.3",
		"image.tag":        "v0.5.19",                    // catalog pins the build
		"image.repository": "ghcr.io/modelsphere/sglang", // site picks the mirror
	} {
		got, ok := values.Get(p.Values(), path)
		if !ok || got != want {
			t.Errorf("%s = %#v (present=%v), want %#v", path, got, ok, want)
		}
	}
}

func TestComposeRecordsProvenancePerLayer(t *testing.T) {
	p, err := Compose(testInput())
	if err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]string{
		"extraArgs":             values.LayerCatalog,
		"model.localPath":       values.LayerSite,
		"cache.maxSlotsPerNode": values.LayerDerived,
	} {
		if got := p.LayerOf(path); got != want {
			t.Errorf("provenance[%s] = %q, want %q", path, got, want)
		}
	}
}

// A site that mirrors nothing writes no repository at all: the catalog's is
// already there, and a site layer restating it would make the plan say the site
// chose a registry it never named.
func TestNoMirrorLeavesTheCatalogImageAlone(t *testing.T) {
	in := testInput()
	in.Profile.Registry.Mirror = ""
	p, err := Compose(in)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := values.Get(p.Values(), "image.repository"); got != "lmsysorg/sglang" {
		t.Errorf("image.repository = %#v, want the catalog's", got)
	}
	if p.LayerOf("image.repository") != values.LayerCatalog {
		t.Errorf("provenance = %q, want the catalog", p.LayerOf("image.repository"))
	}
	if _, ok := values.Get(p.LayerValues()[values.LayerSite], "image.repository"); ok {
		t.Error("the site document must not restate the repository it did not rewrite")
	}
}

// The charts' schema allows only repository and tag under image.
func TestComposeDoesNotProjectTheImageDigest(t *testing.T) {
	in := testInput()
	in.Resolved.Variant.Image.Digest = "sha256:d6e7288627be8b02be88e4bba38e73f6d50e2826869f753c13a4c4385ab3eda9"
	p, err := Compose(in)
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := values.Get(p.Values(), "image.digest"); ok {
		t.Errorf("image.digest = %#v, want it absent", got)
	}
}

// The mirror is an override like any other: visible in the plan as the site
// shadowing the catalog, rather than the catalog's value never being there.
func TestMirrorShadowsTheCatalogRepository(t *testing.T) {
	p, err := Compose(testInput())
	if err != nil {
		t.Fatal(err)
	}
	if p.LayerOf("image.repository") != values.LayerSite {
		t.Errorf("provenance = %q, want the site", p.LayerOf("image.repository"))
	}
	var found bool
	for _, s := range p.Shadowed() {
		if s.Path == "image.repository" {
			found = true
			if s.By != values.LayerSite || len(s.Under) != 1 || s.Under[0] != values.LayerCatalog {
				t.Errorf("unexpected shadow: %+v", s)
			}
		}
	}
	if !found {
		t.Errorf("the rewrite must show as a shadowed value: %+v", p.Shadowed())
	}
}

// The chart's own comment: 1 slot for an 8-GPU model, 4 for a 2-GPU one.
func TestDerivedMaxSlotsFollowsTheChartsRule(t *testing.T) {
	for gpus, want := range map[int]int{8: 1, 2: 4, 1: 8} {
		in := testInput()
		in.Resolved.Variant.Requires.GPUs = gpus
		p, err := Compose(in)
		if err != nil {
			t.Fatal(err)
		}
		got, _ := values.Get(p.Values(), "cache.maxSlotsPerNode")
		if got != want {
			t.Errorf("%d GPUs: maxSlotsPerNode = %v, want %d", gpus, got, want)
		}
	}
}

// cache.* is site-owned, so the site is the layer that can override the derived
// value -- it is the one that knows the node shapes the rule is guessing from.
func TestDerivedYieldsToAnExplicitOverride(t *testing.T) {
	in := testInput()
	in.Profile.Extra = values.Tree{"cache": map[string]any{"maxSlotsPerNode": 3}}
	p, err := Compose(in)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := values.Get(p.Values(), "cache.maxSlotsPerNode")
	if got != 3 {
		t.Fatalf("maxSlotsPerNode = %v, want the override 3", got)
	}
	if p.LayerOf("cache.maxSlotsPerNode") != values.LayerSite {
		t.Fatalf("an explicit value must be attributed to the layer that set it, not to derived")
	}
}

// No layer is fenced off from a key any more. A form may repoint the host cache
// path the site set, and the merge order is what decides the outcome.
func TestFormMaySetASiteKey(t *testing.T) {
	in := testInput()
	in.Overrides = values.Tree{"cache": map[string]any{"hostPath": "/tmp/whatever"}}
	p, err := Compose(in)
	if err != nil {
		t.Fatal(err)
	}
	if v, _ := values.Get(p.Values(), "cache.hostPath"); v != "/tmp/whatever" {
		t.Errorf("the later layer wins: cache.hostPath = %v", v)
	}
	if p.LayerOf("cache.hostPath") != values.LayerForm {
		t.Errorf("attributed to %q, want form", p.LayerOf("cache.hostPath"))
	}
}

// Taking over extraArgs is the case worth reporting: helm replaces a list
// wholesale, so this drops every flag the variant was validated with. It is
// allowed, and it turns up in Shadowed rather than in an error.
func TestFormOverrideOfACatalogKeyIsReportedNotRefused(t *testing.T) {
	in := testInput()
	in.Overrides = values.Tree{"extraArgs": []any{"--tp-size=2"}}
	p, err := Compose(in)
	if err != nil {
		t.Fatal(err)
	}
	if v, _ := values.Get(p.Values(), "extraArgs"); len(v.([]any)) != 1 {
		t.Errorf("the later layer wins outright: %v", v)
	}
	var found bool
	for _, s := range p.Shadowed() {
		if s.Path != "extraArgs" {
			continue
		}
		found = true
		if s.By != values.LayerForm || len(s.Under) != 1 || s.Under[0] != values.LayerCatalog {
			t.Errorf("extraArgs: %s over %v, want form over [catalog]", s.By, s.Under)
		}
	}
	if !found {
		t.Errorf("extraArgs must be reported as shadowed, got %v", p.Shadowed())
	}
}

func TestComposeAllowsFormToSetScalingAndScheduling(t *testing.T) {
	in := testInput()
	in.Overrides = values.Tree{
		"replicaCount": 2,
		"scaler":       map[string]any{"maxReplicas": 8},
		"nodeSelector": map[string]any{"pool": "gpu"},
	}
	p, err := Compose(in)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := values.Get(p.Values(), "scaler.maxReplicas"); got != 8 {
		t.Fatalf("scaler.maxReplicas = %v, want 8", got)
	}
}

func TestComposeNeedsANamespaceFromSomewhere(t *testing.T) {
	in := testInput()
	in.Profile.Namespace = ""
	if _, err := Compose(in); err == nil {
		t.Fatal("expected a refusal rather than a release in whatever namespace is current")
	}
}

func TestHashCoversValuesButNotProvenance(t *testing.T) {
	a, err := Compose(testInput())
	if err != nil {
		t.Fatal(err)
	}
	b, err := Compose(testInput())
	if err != nil {
		t.Fatal(err)
	}
	if a.Hash != b.Hash {
		t.Fatal("identical inputs must hash identically")
	}
	in := testInput()
	in.Overrides = values.Tree{"replicaCount": 4}
	c, err := Compose(in)
	if err != nil {
		t.Fatal(err)
	}
	if c.Hash == a.Hash {
		t.Fatal("a changed value must change the hash")
	}
}

func TestFormCanSetServiceIDAndOverrideLocalPath(t *testing.T) {
	in := testInput()
	in.Overrides = values.Tree{
		"serviceId": "qwen-01-glm",
		"model":     map[string]any{"localPath": "/mnt/disk1/models/moved"},
	}
	p, err := Compose(in)
	if err != nil {
		t.Fatal(err)
	}
	if v, _ := values.Get(p.Values(), "serviceId"); v != "qwen-01-glm" {
		t.Errorf("serviceId = %v", v)
	}
	if v, _ := values.Get(p.Values(), "model.localPath"); v != "/mnt/disk1/models/moved" {
		t.Errorf("localPath = %v, want the override", v)
	}
	if p.LayerOf("model.localPath") != values.LayerForm {
		t.Errorf("an overridden path must be attributed to the form, got %q", p.LayerOf("model.localPath"))
	}
}

func TestLocalPathDefaultsFromTheSiteTemplate(t *testing.T) {
	p, err := Compose(testInput())
	if err != nil {
		t.Fatal(err)
	}
	if v, _ := values.Get(p.Values(), "model.localPath"); v != "/mnt/disk0/models/GLM-5.3" {
		t.Errorf("localPath = %v", v)
	}
	if p.LayerOf("model.localPath") != values.LayerSite {
		t.Errorf("the template default must be attributed to the site, got %q", p.LayerOf("model.localPath"))
	}
}

func TestNoSourceKeepsTheCatalogsEmptyLocalPath(t *testing.T) {
	in := testInput()
	in.Resolved.Source = catalog.Source{}
	in.Resolved.Variant.Values = values.Tree{"model": map[string]any{"localPath": ""}}
	p, err := Compose(in)
	if err != nil {
		t.Fatal(err)
	}
	if v, _ := values.Get(p.Values(), "model.localPath"); v != "" {
		t.Errorf("localPath = %v, want the catalog's empty path", v)
	}
	if p.LayerOf("model.localPath") != values.LayerCatalog {
		t.Errorf("an empty path must stay the catalog's, got %q", p.LayerOf("model.localPath"))
	}
}

// The cache section does not exist in every chart version, so a site that turns
// it off must produce no cache key at all -- not even a derived one.
func TestDisabledCacheEmitsNothing(t *testing.T) {
	in := testInput()
	in.Profile.Cache = site.Cache{}
	p, err := Compose(in)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range values.LeafPaths(p.Values()) {
		if strings.HasPrefix(path, "cache") {
			t.Errorf("a disabled cache leaked %s", path)
		}
	}
	if _, ok := p.Values()["cache"]; ok {
		t.Error("the cache key itself must be absent")
	}
}

func TestEnabledCacheStillDerivesSlots(t *testing.T) {
	p, err := Compose(testInput())
	if err != nil {
		t.Fatal(err)
	}
	if v, _ := values.Get(p.Values(), "cache.maxSlotsPerNode"); v != 1 {
		t.Fatalf("maxSlotsPerNode = %v, want 1", v)
	}
}

// Every feature's flag is written down. A site that says nothing gets all of
// them on but routing, which route.enabled leaves off.
func TestFeatureDefaultsAreExplicit(t *testing.T) {
	p, err := Compose(testInput())
	if err != nil {
		t.Fatal(err)
	}
	for feature, want := range map[string]bool{
		"cart":           true,
		"modelRoute":     false,
		"sloRequirement": true,
		"scaler":         true,
		"serviceMonitor": true,
	} {
		v, ok := values.Get(p.Values(), feature+".enabled")
		if !ok {
			t.Errorf("%s.enabled is not written down", feature)
			continue
		}
		if v != want {
			t.Errorf("%s.enabled = %v, want %v", feature, v, want)
		}
	}
}

// The site profile's defaults.features land in the defaults layer, beneath the
// variant.
func TestSiteFeatureDefaults(t *testing.T) {
	in := testInput()
	off := false
	in.Profile.Defaults.Features = site.FeatureDefaults{Scaler: &off, ServiceMonitor: &off}
	p, err := Compose(in)
	if err != nil {
		t.Fatal(err)
	}
	for feature, want := range map[string]bool{"scaler": false, "serviceMonitor": false, "cart": true, "sloRequirement": true} {
		if v, _ := values.Get(p.Values(), feature+".enabled"); v != want {
			t.Errorf("%s.enabled = %v, want %v", feature, v, want)
		}
		if got := p.LayerOf(feature + ".enabled"); got != values.LayerDefaults {
			t.Errorf("%s.enabled from %q, want %q", feature, got, values.LayerDefaults)
		}
	}
}

// A variant's own flag stands over the site's default, and the form can still
// turn it off. modelRoute is a site fact the variant cannot turn on.
func TestVariantFeatureDefaultsStand(t *testing.T) {
	in := testInput()
	off := false
	in.Profile.Defaults.Features = site.FeatureDefaults{Scaler: &off}
	in.Resolved.Variant.Values["scaler"] = map[string]any{"enabled": true}
	in.Resolved.Variant.Values["serviceMonitor"] = map[string]any{"enabled": true}
	in.Resolved.Variant.Values["cart"] = map[string]any{"enabled": false}
	in.Resolved.Variant.Values["modelRoute"] = map[string]any{"enabled": true}
	in.Overrides = values.Tree{"serviceMonitor": map[string]any{"enabled": false}}
	p, err := Compose(in)
	if err != nil {
		t.Fatal(err)
	}
	for feature, want := range map[string]struct {
		on    bool
		layer string
	}{
		"scaler":         {true, values.LayerCatalog},
		"cart":           {false, values.LayerCatalog},
		"serviceMonitor": {false, values.LayerForm},
		"sloRequirement": {true, values.LayerDefaults},
		"modelRoute":     {false, values.LayerSite},
	} {
		if v, _ := values.Get(p.Values(), feature+".enabled"); v != want.on {
			t.Errorf("%s.enabled = %v, want %v", feature, v, want.on)
		}
		if got := p.LayerOf(feature + ".enabled"); got != want.layer {
			t.Errorf("%s.enabled from %q, want %q", feature, got, want.layer)
		}
	}
}

// route.enabled is the site's routing default, and the form still decides.
func TestSiteRouteEnabled(t *testing.T) {
	in := testInput()
	in.Profile.Route.Enabled = true
	p, err := Compose(in)
	if err != nil {
		t.Fatal(err)
	}
	if v, _ := values.Get(p.Values(), "modelRoute.enabled"); v != true {
		t.Errorf("modelRoute.enabled = %v, want true", v)
	}
	if got := p.LayerOf("modelRoute.enabled"); got != values.LayerSite {
		t.Errorf("modelRoute.enabled from %q, want %q", got, values.LayerSite)
	}
	in.Overrides = values.Tree{"modelRoute": map[string]any{"enabled": false}}
	if p, err = Compose(in); err != nil {
		t.Fatal(err)
	}
	if v, _ := values.Get(p.Values(), "modelRoute.enabled"); v != false {
		t.Errorf("the form's off did not take: %v", v)
	}
}

// A flag swiss cannot set is not swiss's to write down. metricsMock was pinned
// off in every plan, which put a key nothing here can change into every deploy
// and every diff.
func TestPlanWritesNoMetricsMock(t *testing.T) {
	p, err := Compose(testInput())
	if err != nil {
		t.Fatal(err)
	}
	if v, ok := values.Get(p.Values(), "metricsMock.enabled"); ok {
		t.Errorf("metricsMock.enabled = %v; a plan must not mention it at all", v)
	}
}

// Filling in scaling numbers turns the scaler on; naming a route turns routing
// on. Neither leans on a chart default.
func TestTouchingASectionEnablesIt(t *testing.T) {
	in := testInput()
	off := false
	in.Profile.Defaults.Features = site.FeatureDefaults{Scaler: &off, SLORequirement: &off}
	in.Overrides = values.Tree{
		"scaler":     map[string]any{"maxReplicas": 8},
		"modelRoute": map[string]any{"nginx": map[string]any{"route": "glm-5"}},
	}
	p, err := Compose(in)
	if err != nil {
		t.Fatal(err)
	}
	for _, feature := range []string{"scaler", "modelRoute"} {
		if v, _ := values.Get(p.Values(), feature+".enabled"); v != true {
			t.Errorf("%s.enabled = %v, want true", feature, v)
		}
	}
	if v, _ := values.Get(p.Values(), "sloRequirement.enabled"); v != false {
		t.Errorf("an untouched feature keeps the site's default: %v", v)
	}
}

// An explicit off wins over both the default and the touched rule.
func TestFormCanTurnAFeatureOff(t *testing.T) {
	in := testInput()
	in.Overrides = values.Tree{"cart": map[string]any{"enabled": false}}
	p, err := Compose(in)
	if err != nil {
		t.Fatal(err)
	}
	if v, _ := values.Get(p.Values(), "cart.enabled"); v != false {
		t.Fatalf("cart.enabled = %v, want false", v)
	}
	if p.LayerOf("cart.enabled") != values.LayerForm {
		t.Errorf("an explicit choice belongs to the form, got %q", p.LayerOf("cart.enabled"))
	}
}

func TestLayerValuesSplitByProvenance(t *testing.T) {
	p, err := Compose(testInput())
	if err != nil {
		t.Fatal(err)
	}
	layers := p.LayerValues()
	if _, ok := values.Get(layers[values.LayerCatalog], "extraArgs"); !ok {
		t.Error("extraArgs belongs to the catalog document")
	}
	// The catalog's repository is carried as the catalog wrote it, and the
	// site's mirror overrides it in merge order rather than replacing it out of
	// sight -- which is what makes the rewrite readable as a shadowed value.
	if got, _ := values.Get(layers[values.LayerCatalog], "image.repository"); got != "lmsysorg/sglang" {
		t.Errorf("the catalog document must carry its own repository, got %#v", got)
	}
	if got, _ := values.Get(layers[values.LayerSite], "image.repository"); got != "ghcr.io/modelsphere/sglang" {
		t.Errorf("the site document must carry the mirror, got %#v", got)
	}
	files := p.ValuesFiles()
	if len(files) < 3 || files[0] != "defaults.yaml" || files[1] != "catalog.yaml" {
		t.Fatalf("values files must be in merge order: %v", files)
	}
}

// The edit layer is applied last and labelled, so it is visible wherever the
// plan is.
func TestEditLayerWinsLast(t *testing.T) {
	in := testInput()
	in.Overrides = values.Tree{"replicaCount": 2}
	in.Edits = values.Tree{
		"replicaCount": 9,
		"extraArgs":    []any{"--tp-size=4"}, // takes over the whole list from the catalog
		"somethingNew": "value",
	}
	p, err := Compose(in)
	if err != nil {
		t.Fatal(err)
	}
	if v, _ := values.Get(p.Values(), "replicaCount"); v != 9 {
		t.Errorf("edits apply last: replicaCount = %v", v)
	}
	if v, _ := values.Get(p.Values(), "extraArgs"); len(v.([]any)) != 1 {
		t.Errorf("edits may set a catalog key: %v", v)
	}
	for _, path := range []string{"replicaCount", "extraArgs", "somethingNew"} {
		if p.LayerOf(path) != values.LayerEdit {
			t.Errorf("%s should be attributed to edit, got %q", path, p.LayerOf(path))
		}
	}
}

// model.gpuResource is written only when it is not the charts' default, so an
// nvidia plan renders as it did before the key existed.
func TestComposeGPUResource(t *testing.T) {
	for name, tc := range map[string]struct {
		edit func(*Input)
		want any // nil: not written
		err  string
	}{
		"nvidia default": {edit: func(*Input) {}},
		"vendor default": {
			edit: func(in *Input) {
				in.Resolved.Variant.Requires.Vendor = "ascend"
				in.Resolved.Variant.Chart.Version = "0.9.29"
			},
			want: "huawei.com/Ascend910",
		},
		"from inventory": {
			edit: func(in *Input) {
				in.GPUResource = "volcano.sh/Ascend910B4-1"
				in.Resolved.Variant.Chart.Version = "0.9.29"
			},
			want: "volcano.sh/Ascend910B4-1",
		},
		"inventory nvidia": {edit: func(in *Input) { in.GPUResource = DefaultGPUResource }},
		"cpu only": {
			edit: func(in *Input) {
				in.GPUResource = "volcano.sh/Ascend910B4-1"
				in.Resolved.Variant.Requires.GPUs = 0
			},
		},
		"site sets it": {
			edit: func(in *Input) {
				in.GPUResource = "volcano.sh/Ascend910B4-1"
				in.Profile.Extra = values.Tree{"model": map[string]any{"gpuResource": "example.com/npu"}}
			},
			want: "example.com/npu",
		},
		"chart too old": {
			edit: func(in *Input) { in.GPUResource = "volcano.sh/Ascend910B4-1" },
			err:  "sglang 0.9.29 or newer",
		},
		"chart unknown": {
			edit: func(in *Input) {
				in.GPUResource = "volcano.sh/Ascend910B4-1"
				in.Resolved.Variant.Chart.Name = "mock-llmd"
			},
			want: "volcano.sh/Ascend910B4-1",
		},
	} {
		t.Run(name, func(t *testing.T) {
			in := testInput()
			tc.edit(&in)
			p, err := Compose(in)
			if tc.err != "" {
				if err == nil || !strings.Contains(err.Error(), tc.err) {
					t.Fatalf("err = %v, want %q", err, tc.err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			got, _ := values.Get(p.Values(), "model.gpuResource")
			if got != tc.want {
				t.Fatalf("model.gpuResource = %v, want %v", got, tc.want)
			}
		})
	}
}

// Product affinity is derived, so the catalog's or the site's own required
// node affinity stands; the form's own terms carry it instead.
func TestComposeGPUNodeSelectorTerms(t *testing.T) {
	const path = "affinity.nodeAffinity.requiredDuringSchedulingIgnoredDuringExecution.nodeSelectorTerms"
	pin := values.Tree{"key": "k", "operator": "In", "values": []any{"p"}}
	terms := []any{values.Tree{"matchExpressions": []any{pin}}}
	theirs := values.Tree{"key": "storage", "operator": "In", "values": []any{"true"}}

	in := testInput()
	in.GPUNodeSelectorTerms = terms
	p, err := Compose(in)
	if err != nil {
		t.Fatal(err)
	}
	if p.LayerOf(path) != values.LayerDerived {
		t.Fatalf("terms are %q's, want derived", p.LayerOf(path))
	}

	for _, layer := range []string{"catalog", "form"} {
		in := testInput()
		in.GPUNodeSelectorTerms = terms
		tree := values.Tree{}
		if err := values.Set(tree, path, []any{values.Tree{"matchExpressions": []any{theirs}}}); err != nil {
			t.Fatal(err)
		}
		if layer == "catalog" {
			values.Merge(in.Resolved.Variant.Values, tree, values.LayerCatalog, nil)
		} else {
			in.Overrides = tree
		}
		p, err := Compose(in)
		if err != nil {
			t.Fatal(err)
		}
		if got := p.LayerOf(path); got != layer {
			t.Errorf("%s set terms, but they are %q's", layer, got)
		}
		if _, set := values.Get(p.Layers[values.LayerDerived], path); set {
			t.Errorf("%s set terms, but derived set them too", layer)
		}
		got, _ := values.Get(p.Values(), path)
		want := []any{values.Tree{"matchExpressions": []any{theirs}}}
		if layer == "form" {
			want = []any{values.Tree{"matchExpressions": []any{theirs, pin}}}
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s set terms: got %v, want %v", layer, got, want)
		}
	}
}

func TestAndTerms(t *testing.T) {
	expr := func(key, op string, v ...any) values.Tree {
		return values.Tree{"key": key, "operator": op, "values": v}
	}
	term := func(e ...any) values.Tree { return values.Tree{"matchExpressions": e} }
	pin := []any{term(expr("gpu", "In", "H800"))}

	if got := AndTerms(nil, pin); !reflect.DeepEqual(got, pin) {
		t.Errorf("no terms: got %v, want the pin", got)
	}
	terms := []any{
		term(expr("storage", "In", "true")),
		term(expr("gpu", "In", "H100"), expr("gpu", "NotIn", "H800-bad")),
	}
	want := []any{
		term(expr("storage", "In", "true"), expr("gpu", "In", "H800")),
		term(expr("gpu", "In", "H800"), expr("gpu", "NotIn", "H800-bad")),
	}
	if got := AndTerms(terms, pin); !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
	if n := len(terms[0].(values.Tree)["matchExpressions"].([]any)); n != 1 {
		t.Errorf("the terms passed in were changed: %v", terms)
	}
}

func videoInput() Input {
	in := testInput()
	in.Resolved.Model = "minimax-h3"
	in.Resolved.Source = catalog.Source{HF: "MiniMaxAI/MiniMax-H3"}
	in.Resolved.ServedName = "minimax-h3"
	in.Resolved.Variant = catalog.Variant{
		ID:       "h3-h100",
		Engine:   catalog.EngineVideo,
		Chart:    catalog.Chart{Name: "minimax-h3", Version: "0.3.0"},
		Requires: catalog.Requires{GPUs: 4},
	}
	in.Release = "h3"
	return in
}

// A video chart has no compile cache: a site with the cache on must not write
// a cache section into it, while the identity fields still land where every
// chart reads them.
func TestVideoTakesNoCacheButKeepsTheModelFields(t *testing.T) {
	p, err := Compose(videoInput())
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := p.Values()["cache"]; ok {
		t.Errorf("video plan carries a cache section: %v", p.Values()["cache"])
	}
	for path, want := range map[string]any{
		"model.localPath": "/mnt/disk0/models/MiniMax-H3",
		"model.gpus":      "4",
		"model.name":      "minimax-h3",
	} {
		if got, _ := values.Get(p.Values(), path); got != want {
			t.Errorf("%s = %v, want %v", path, got, want)
		}
	}
	if _, ok := values.Get(p.Values(), "image.repository"); ok {
		t.Error("a video variant names no image, so the plan must not write one")
	}
	if p.Engine != catalog.EngineVideo || p.Chart.Name != "minimax-h3" {
		t.Errorf("plan engine/chart = %s/%s", p.Engine, p.Chart.Name)
	}
}

func videoRouted() Input {
	in := videoInput()
	in.Profile.Route = site.Route{Enabled: true, Gateway: "https://gw.example/"}
	in.Overrides = values.Tree{"serviceId": "h3"}
	return in
}

// A video service hands out download links, so it is told the address the
// status page shows for it: the site gateway plus its route.
func TestVideoIsToldItsPublicURL(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*Input)
		want any
	}{
		{"serviceId names the route", func(*Input) {}, "https://gw.example/h3"},
		{"an explicit route wins", func(in *Input) {
			in.Overrides["modelRoute"] = values.Tree{"nginx": values.Tree{"route": "video"}}
		}, "https://gw.example/video"},
		{"no gateway, no url", func(in *Input) { in.Profile.Route.Gateway = "" }, nil},
		{"no serviceId or route, no url", func(in *Input) { delete(in.Overrides, "serviceId") }, nil},
		// RouteOf takes only a string, so a number names nothing and the URL
		// would be the release name's, which the chart may not publish.
		{"a non-string serviceId names no route", func(in *Input) { in.Overrides["serviceId"] = 123 }, nil},
		{"routing off, no url", func(in *Input) { in.Overrides["modelRoute"] = values.Tree{"enabled": false} }, nil},
		{"the form's url stands", func(in *Input) {
			in.Overrides["modelRoute"] = values.Tree{"url": "https://cdn.example/h3"}
		}, "https://cdn.example/h3"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := videoRouted()
			tc.edit(&in)
			p, err := Compose(in)
			if err != nil {
				t.Fatal(err)
			}
			got, _ := values.Get(p.Values(), "modelRoute.url")
			if got != tc.want {
				t.Fatalf("modelRoute.url = %v, want %v", got, tc.want)
			}
		})
	}
}

// The LLM charts refuse a key their schema does not know.
func TestLLMIsNotToldAPublicURL(t *testing.T) {
	in := testInput()
	in.Profile.Route = site.Route{Enabled: true, Gateway: "https://gw.example"}
	p, err := Compose(in)
	if err != nil {
		t.Fatal(err)
	}
	if v, ok := values.Get(p.Values(), "modelRoute.url"); ok {
		t.Fatalf("an LLM plan must carry no modelRoute.url, got %v", v)
	}
}

func TestModelRequiredAffinityCombinesEffectiveTerms(t *testing.T) {
	term := func(key, value string) any {
		return values.Tree{"matchExpressions": []any{values.Tree{"key": key, "operator": "In", "values": []any{value}}}}
	}
	for _, layer := range []string{"catalog", "site", "form"} {
		t.Run(layer, func(t *testing.T) {
			in := testInput()
			existing := []any{term("zone", "a"), term("zone", "b")}
			tree := values.Tree{}
			if err := values.Set(tree, requiredNodeTerms, existing); err != nil {
				t.Fatal(err)
			}
			switch layer {
			case "catalog":
				values.Merge(in.Resolved.Variant.Values, tree, "", nil)
			case "site":
				in.Profile.Extra = tree
			case "form":
				in.Overrides = tree
			}
			in.GPUNodeSelectorTerms = []any{term("gpu", "h100")}
			in.ModelNodeSelectorTerms = []any{term("model.modelsphere.dev/qwen", "ready"), term("model.modelsphere.dev/other", "ready")}
			p, err := Compose(in)
			if err != nil {
				t.Fatal(err)
			}
			want := existing
			if layer == "form" {
				want = AndTerms(want, in.GPUNodeSelectorTerms)
			}
			want = AndTerms(want, in.ModelNodeSelectorTerms)
			got, _ := values.Get(p.Values(), requiredNodeTerms)
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("got %#v, want %#v", got, want)
			}
			if len(got.([]any)) != 4 {
				t.Fatal("expected Cartesian AND of both OR lists")
			}
		})
	}
}

func TestModelPreferredAffinityAppendsEffectiveRules(t *testing.T) {
	const path = "affinity.nodeAffinity.preferredDuringSchedulingIgnoredDuringExecution"
	for _, layer := range []string{"catalog", "site", "form", "none"} {
		t.Run(layer, func(t *testing.T) {
			in := testInput()
			have := []any{values.Tree{"weight": 20, "preference": values.Tree{"matchExpressions": []any{values.Tree{"key": "zone", "operator": "In", "values": []any{"a"}}}}}}
			tree := values.Tree{}
			if err := values.Set(tree, path, have); err != nil {
				t.Fatal(err)
			}
			switch layer {
			case "catalog":
				values.Merge(in.Resolved.Variant.Values, tree, "", nil)
			case "site":
				in.Profile.Extra = tree
			case "form":
				in.Overrides = tree
			case "none":
				have = nil
			}
			in.ModelPreferredTerms = []any{values.Tree{"weight": 100, "preference": values.Tree{"matchExpressions": []any{values.Tree{"key": "model.modelsphere.dev/qwen", "operator": "In", "values": []any{"ready"}}}}}}
			p, err := Compose(in)
			if err != nil {
				t.Fatal(err)
			}
			got, _ := values.Get(p.Values(), path)
			if want := append(have, in.ModelPreferredTerms...); !reflect.DeepEqual(got, want) {
				t.Fatalf("got %#v want %#v", got, want)
			}
		})
	}
}
