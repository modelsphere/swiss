package server

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/modelsphere/swiss/internal/catalog"
	"github.com/modelsphere/swiss/internal/cluster"
	"github.com/modelsphere/swiss/internal/testutil/cases"
)

type aggCase struct {
	Name        string    `json:"name"`
	Description string    `json:"description"`
	NoConfig    bool      `json:"noConfig,omitempty"`
	Query       string    `json:"query"`
	Catalogs    []aggCat  `json:"catalogs,omitempty"`
	Expected    aggExpect `json:"expected"`
}

type aggCat struct {
	Name    string     `json:"name"`
	Schema  string     `json:"schema,omitempty"`
	Site    string     `json:"site,omitempty"`
	Default bool       `json:"default,omitempty"`
	Missing bool       `json:"missing,omitempty"`
	Models  []aggModel `json:"models,omitempty"`
}

type aggModel struct {
	Name           string       `json:"name"`
	DisplayName    string       `json:"displayName,omitempty"`
	Description    string       `json:"description,omitempty"`
	Family         string       `json:"family,omitempty"`
	Tags           []string     `json:"tags,omitempty"`
	Deprecated     any          `json:"deprecated,omitempty"`
	HF             string       `json:"hf,omitempty"`
	Revision       string       `json:"revision,omitempty"`
	SizeGiB        float64      `json:"sizeGiB,omitempty"`
	DefaultVariant string       `json:"defaultVariant,omitempty"`
	Variants       []aggVariant `json:"variants"`
	Tuning         []aggTuning  `json:"tuning,omitempty"`
}

type aggVariant struct {
	ID           string `json:"id"`
	Version      string `json:"version,omitempty"`
	Digest       string `json:"digest,omitempty"`
	Engine       string `json:"engine,omitempty"`
	Description  string `json:"description,omitempty"`
	Chart        string `json:"chart,omitempty"`
	ChartVersion string `json:"chartVersion,omitempty"`
	GPUs         int    `json:"gpus,omitempty"`
	ServedName   string `json:"servedName,omitempty"`
	Replaces     string `json:"replaces,omitempty"`
	Deprecated   any    `json:"deprecated,omitempty"`
}

type aggTuning struct {
	Baseline  string   `json:"baseline"`
	Optimized string   `json:"optimized"`
	Uplift    *float64 `json:"uplift,omitempty"`
}

type aggExpect struct {
	Status   int           `json:"status"`
	Error    string        `json:"error,omitempty"`
	Exact    bool          `json:"exact,omitempty"`
	Shape    string        `json:"shape,omitempty"`
	Index    *bool         `json:"index,omitempty"`
	Name     string        `json:"name,omitempty"`
	Schema   string        `json:"schema,omitempty"`
	Site     string        `json:"site,omitempty"`
	Catalogs []aggExpHead  `json:"catalogs,omitempty"`
	Models   []aggExpModel `json:"models,omitempty"`
}

type aggExpHead struct {
	Name   string `json:"name"`
	Schema string `json:"schema"`
	Site   string `json:"site,omitempty"`
}

type aggExpModel struct {
	Name           string          `json:"name"`
	DisplayName    string          `json:"displayName,omitempty"`
	Description    string          `json:"description,omitempty"`
	Family         string          `json:"family,omitempty"`
	Tags           []string        `json:"tags,omitempty"`
	Deprecated     any             `json:"deprecated,omitempty"`
	HF             string          `json:"hf,omitempty"`
	Revision       string          `json:"revision,omitempty"`
	SizeGiB        float64         `json:"sizeGiB,omitempty"`
	DefaultVariant string          `json:"defaultVariant"`
	Variants       []aggExpVariant `json:"variants"`
	Tuning         []aggExpTuning  `json:"tuning,omitempty"`
}

type aggExpVariant struct {
	ID          string `json:"id"`
	Version     string `json:"version,omitempty"`
	Digest      string `json:"digest,omitempty"`
	Engine      string `json:"engine,omitempty"`
	Catalog     string `json:"catalog,omitempty"`
	ServedName  string `json:"servedName,omitempty"`
	Description string `json:"description,omitempty"`
	Chart       string `json:"chart,omitempty"`
	GPUs        int    `json:"gpus,omitempty"`
	Replaces    string `json:"replaces,omitempty"`
}

type aggExpTuning struct {
	BaselineID       string   `json:"baselineId"`
	BaselineVersion  string   `json:"baselineVersion,omitempty"`
	OptimizedID      string   `json:"optimizedId"`
	OptimizedVersion string   `json:"optimizedVersion,omitempty"`
	Uplift           *float64 `json:"uplift,omitempty"`
}

type preparedCat struct {
	name, schema, site, url, source string
	missing                         bool
	isDefault                       bool
}

func TestCatalogAggregate(t *testing.T) {
	cases.Run(t, "testdata/catalog-aggregate", func(t *testing.T, tc aggCase) {
		runAggregateCase(t, tc)
	})
}

func runAggregateCase(t *testing.T, tc aggCase) {
	t.Helper()
	if tc.Query == "" || tc.Expected.Status == 0 {
		t.Fatal("query and expected.status are required")
	}
	prepared := writeCaseCatalogs(t, tc.Catalogs)
	srv := aggregateServer(t, tc.NoConfig, prepared)
	code, body, raw := getBody(t, srv, tc.Query)
	if code != tc.Expected.Status {
		t.Fatalf("status %d, want %d: %s", code, tc.Expected.Status, raw)
	}
	assertError(t, body, tc.Expected)
	if code != http.StatusOK {
		if _, ok := body["models"]; ok {
			t.Fatalf("error response includes models: %s", raw)
		}
		if _, ok := body["catalogs"]; ok {
			t.Fatalf("error response includes catalogs: %s", raw)
		}
		return
	}
	switch tc.Expected.Shape {
	case "aggregate":
		assertAggregate(t, srv, body, raw, tc, prepared)
	case "single":
		assertSingle(t, body, raw, tc.Expected, prepared)
	default:
		t.Fatalf("shape %q", tc.Expected.Shape)
	}
}

func assertError(t *testing.T, body map[string]any, want aggExpect) {
	t.Helper()
	if want.Error == "" {
		return
	}
	msg := str(body["error"])
	if want.Exact {
		if msg != want.Error {
			t.Fatalf("error %q, want %q", msg, want.Error)
		}
		return
	}
	if !strings.Contains(msg, want.Error) {
		t.Fatalf("error %q, want it to contain %q", msg, want.Error)
	}
}

func assertAggregate(t *testing.T, srv *httptest.Server, body map[string]any, raw []byte, tc aggCase, prepared []preparedCat) {
	t.Helper()
	for _, k := range []string{"name", "ref", "source", "schema", "site", "index"} {
		if _, ok := body[k]; ok {
			t.Errorf("aggregated response includes %s", k)
		}
	}
	if !strings.Contains(string(raw), `"catalog":`) {
		t.Fatalf("aggregated response has no variant catalog: %s", raw)
	}
	heads, ok := body["catalogs"].([]any)
	if !ok {
		t.Fatalf("catalogs = %T %v", body["catalogs"], body["catalogs"])
	}
	if len(heads) != len(tc.Expected.Catalogs) {
		t.Fatalf("catalogs = %v, want %d", heads, len(tc.Expected.Catalogs))
	}
	byName := map[string]preparedCat{}
	for _, p := range prepared {
		byName[p.name] = p
	}
	for i, want := range tc.Expected.Catalogs {
		h, ok := heads[i].(map[string]any)
		if !ok {
			t.Fatalf("catalog %d = %v", i, heads[i])
		}
		if str(h["name"]) != want.Name || str(h["schema"]) != want.Schema || str(h["site"]) != want.Site {
			t.Fatalf("catalog %d = %v, want name %s schema %s site %s", i, h, want.Name, want.Schema, want.Site)
		}
		if !strings.HasPrefix(str(h["ref"]), "sha256:") {
			t.Fatalf("catalog %d ref = %v", i, h["ref"])
		}
		if str(h["source"]) != byName[want.Name].source {
			t.Fatalf("catalog %d source = %v, want %s", i, h["source"], byName[want.Name].source)
		}
	}
	assertModels(t, body["models"], tc.Expected.Models, true)
	// The aggregate tags copies. A later single-catalog read stays untagged.
	for _, p := range prepared {
		if p.missing {
			continue
		}
		code, one, oneRaw := getBody(t, srv, "/api/catalog?catalog="+url.QueryEscape(p.name))
		if code != http.StatusOK {
			t.Fatalf("catalog %s after aggregate: %d %s", p.name, code, oneRaw)
		}
		if strings.Contains(string(oneRaw), `"catalog":`) {
			t.Fatalf("catalog %s gained a catalog field after aggregate: %s", p.name, oneRaw)
		}
		if str(one["name"]) != p.name {
			t.Fatalf("catalog %s after aggregate = %v", p.name, one["name"])
		}
	}
}

func assertSingle(t *testing.T, body map[string]any, raw []byte, want aggExpect, prepared []preparedCat) {
	t.Helper()
	if _, ok := body["catalogs"]; ok {
		t.Errorf("single response includes catalogs")
	}
	if strings.Contains(string(raw), `"catalog":`) {
		t.Fatalf("single response has a catalog field:\n%s", raw)
	}
	if want.Index == nil {
		t.Fatal("single case must set index")
	}
	_, hasIndex := body["index"]
	if hasIndex != *want.Index {
		t.Fatalf("index present = %v, want %v", hasIndex, *want.Index)
	}
	if str(body["name"]) != want.Name || str(body["schema"]) != want.Schema || str(body["site"]) != want.Site {
		t.Fatalf("listing name %v schema %v site %v", body["name"], body["schema"], body["site"])
	}
	if !strings.HasPrefix(str(body["ref"]), "sha256:") || str(body["source"]) == "" {
		t.Fatalf("ref %v source %v", body["ref"], body["source"])
	}
	var src string
	for _, p := range prepared {
		if p.name == want.Name {
			src = p.source
		}
	}
	if str(body["source"]) != src {
		t.Fatalf("source = %v, want %s", body["source"], src)
	}
	assertModels(t, body["models"], want.Models, false)
}

func assertModels(t *testing.T, got any, want []aggExpModel, aggregate bool) {
	t.Helper()
	raw, ok := got.([]any)
	if !ok {
		t.Fatalf("models = %T %v", got, got)
	}
	if len(raw) != len(want) {
		t.Fatalf("models = %v, want %d", modelNames(raw), len(want))
	}
	for i, w := range want {
		m, ok := raw[i].(map[string]any)
		if !ok {
			t.Fatalf("model %d = %v", i, raw[i])
		}
		if _, ok := m["catalog"]; ok {
			t.Errorf("model %s has catalog", w.Name)
		}
		if str(m["name"]) != w.Name || str(m["displayName"]) != w.DisplayName || str(m["description"]) != w.Description ||
			str(m["family"]) != w.Family || str(m["defaultVariant"]) != w.DefaultVariant {
			t.Fatalf("model %d fields = %v", i, m)
		}
		if !slices.Equal(stringList(m["tags"]), w.Tags) {
			t.Fatalf("model %s tags = %v, want %v", w.Name, m["tags"], w.Tags)
		}
		if !reflect.DeepEqual(m["deprecated"], w.Deprecated) {
			t.Fatalf("model %s deprecated = %v (%T), want %v (%T)", w.Name, m["deprecated"], m["deprecated"], w.Deprecated, w.Deprecated)
		}
		src, _ := m["source"].(map[string]any)
		if str(src["hf"]) != w.HF || str(src["revision"]) != w.Revision || num(src["sizeGiB"]) != w.SizeGiB {
			t.Fatalf("model %s source = %v", w.Name, src)
		}
		assertVariants(t, m["variants"], w.Variants, aggregate, w.Name)
		assertTuning(t, m["tuning"], w.Tuning, w.Name)
	}
}

func assertVariants(t *testing.T, got any, want []aggExpVariant, aggregate bool, model string) {
	t.Helper()
	raw, ok := got.([]any)
	if !ok || len(raw) != len(want) {
		t.Fatalf("model %s variants = %v, want %d", model, got, len(want))
	}
	for i, w := range want {
		v, ok := raw[i].(map[string]any)
		if !ok {
			t.Fatalf("model %s variant %d = %v", model, i, raw[i])
		}
		if str(v["id"]) != w.ID {
			t.Fatalf("model %s variant %d id = %v, want %s", model, i, v["id"], w.ID)
		}
		_, has := v["catalog"]
		if aggregate {
			if w.Catalog == "" {
				t.Fatalf("model %s variant %s: expected catalog is empty", model, w.ID)
			}
			if str(v["catalog"]) != w.Catalog {
				t.Fatalf("model %s variant %d catalog = %v, want %s", model, i, v["catalog"], w.Catalog)
			}
		} else if has {
			t.Fatalf("model %s variant %s has catalog %v", model, w.ID, v["catalog"])
		}
		checkStr(t, v, "version", w.Version, model)
		checkStr(t, v, "digest", w.Digest, model)
		checkStr(t, v, "engine", w.Engine, model)
		checkStr(t, v, "servedName", w.ServedName, model)
		checkStr(t, v, "description", w.Description, model)
		checkStr(t, v, "replaces", w.Replaces, model)
		if w.Chart != "" {
			chart, _ := v["chart"].(map[string]any)
			if str(chart["name"]) != w.Chart {
				t.Fatalf("model %s variant %s chart = %v", model, w.ID, chart)
			}
		}
		if w.GPUs != 0 {
			req, _ := v["requires"].(map[string]any)
			if num(req["gpus"]) != float64(w.GPUs) {
				t.Fatalf("model %s variant %s gpus = %v", model, w.ID, req["gpus"])
			}
		}
	}
}

func checkStr(t *testing.T, v map[string]any, key, want, model string) {
	t.Helper()
	if want != "" && str(v[key]) != want {
		t.Fatalf("model %s variant %s %s = %v, want %s", model, str(v["id"]), key, v[key], want)
	}
}

func assertTuning(t *testing.T, got any, want []aggExpTuning, model string) {
	t.Helper()
	if got == nil && len(want) == 0 {
		return
	}
	raw, ok := got.([]any)
	if !ok || len(raw) != len(want) {
		t.Fatalf("model %s tuning = %v, want %d", model, got, len(want))
	}
	for i, w := range want {
		tun, ok := raw[i].(map[string]any)
		if !ok {
			t.Fatalf("model %s tuning %d = %v", model, i, raw[i])
		}
		assertRef(t, tun["baseline"], w.BaselineID, w.BaselineVersion, model)
		assertRef(t, tun["optimized"], w.OptimizedID, w.OptimizedVersion, model)
		if w.Uplift == nil {
			if _, ok := tun["uplift"]; ok {
				t.Fatalf("model %s tuning %d uplift = %v", model, i, tun["uplift"])
			}
			continue
		}
		if num(tun["uplift"]) != *w.Uplift {
			t.Fatalf("model %s tuning %d uplift = %v, want %v", model, i, tun["uplift"], *w.Uplift)
		}
	}
}

func assertRef(t *testing.T, got any, id, version, model string) {
	t.Helper()
	m, ok := got.(map[string]any)
	if !ok || str(m["id"]) != id || str(m["version"]) != version {
		t.Fatalf("model %s ref %v, want %s@%s", model, got, id, version)
	}
}

func writeCaseCatalogs(t *testing.T, cats []aggCat) []preparedCat {
	t.Helper()
	root := t.TempDir()
	out := make([]preparedCat, len(cats))
	for i, c := range cats {
		dir := filepath.Join(root, c.Name)
		p := preparedCat{name: c.Name, schema: c.Schema, site: c.Site, url: dir, isDefault: c.Default}
		if c.Missing {
			p.missing = true
			out[i] = p
			continue
		}
		p.source = writeAggIndex(t, dir, c)
		out[i] = p
	}
	return out
}

func writeAggIndex(t *testing.T, dir string, c aggCat) string {
	t.Helper()
	if c.Schema != "v1" && c.Schema != "v2" {
		t.Fatalf("catalog %s schema %q", c.Name, c.Schema)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	var (
		raw  []byte
		err  error
		name string
	)
	if c.Schema == "v2" {
		name = "index-v2.json"
		raw, err = json.Marshal(v2Index(t, c))
	} else {
		name = "index.json"
		raw, err = json.Marshal(v1Index(t, c))
	}
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func v2Index(t *testing.T, c aggCat) catalog.IndexV2 {
	t.Helper()
	idx := catalog.IndexV2{APIVersion: catalog.APIVersionV2, Site: c.Site, Count: len(c.Models)}
	for _, m := range c.Models {
		if len(m.Variants) == 0 {
			t.Fatalf("model %s has no variants", m.Name)
		}
		vm := catalog.ModelV2{
			Name: m.Name, DisplayName: m.DisplayName, Description: m.Description,
			Family: m.Family, Tags: m.Tags, Deprecated: m.Deprecated,
			Source:         catalog.IndexSource{HF: m.HF, Revision: m.Revision, SizeGiB: m.SizeGiB},
			DefaultVariant: m.DefaultVariant,
		}
		for _, v := range m.Variants {
			vm.Variants = append(vm.Variants, catalog.VariantPinV2{
				ID: v.ID, Version: or(v.Version, "1.0.0"), Digest: or(v.Digest, "sha256:"+v.ID),
				Path: "models/" + m.Name + "/" + v.ID + ".yaml", Engine: or(v.Engine, "vllm"),
				Description: v.Description, ServedName: v.ServedName, Deprecated: v.Deprecated, Replaces: v.Replaces,
				Chart:    catalog.Chart{Name: or(v.Chart, "vllm"), Version: or(v.ChartVersion, "1.0.0")},
				Requires: catalog.Requires{GPUs: orInt(v.GPUs, 1)},
			})
		}
		for _, tun := range m.Tuning {
			vm.Tuning = append(vm.Tuning, catalog.TuningV2{
				Baseline: tun.Baseline, Optimized: tun.Optimized, Uplift: tun.Uplift,
			})
		}
		idx.Models = append(idx.Models, vm)
	}
	return idx
}

func v1Index(t *testing.T, c aggCat) catalog.Index {
	t.Helper()
	idx := catalog.Index{APIVersion: catalog.APIVersion, Site: c.Site, Count: len(c.Models)}
	for _, m := range c.Models {
		if len(m.Tuning) > 0 {
			t.Fatalf("model %s: tuning on a v1 fixture", m.Name)
		}
		if len(m.Variants) == 0 {
			t.Fatalf("model %s has no variants", m.Name)
		}
		ver := "1.0.0"
		digest := "sha256:" + m.Name
		if len(m.Variants) > 0 {
			ver = or(m.Variants[0].Version, ver)
			digest = or(m.Variants[0].Digest, digest)
		}
		def := m.DefaultVariant
		if def == "" && len(m.Variants) > 0 {
			def = m.Variants[0].ID
		}
		im := catalog.IndexModel{
			Name: m.Name, DisplayName: m.DisplayName, Description: m.Description,
			Family: m.Family, Tags: m.Tags, Deprecated: m.Deprecated,
			Source: catalog.IndexSource{HF: m.HF, Revision: m.Revision, SizeGiB: m.SizeGiB},
			Latest: ver,
		}
		iv := catalog.IndexVersion{Version: ver, Path: "models/" + m.Name + ".yaml", Digest: digest}
		for _, v := range m.Variants {
			iv.Variants = append(iv.Variants, catalog.IndexVariant{
				ID: v.ID, Engine: or(v.Engine, "vllm"), Default: v.ID == def, Description: v.Description,
				Chart:    catalog.Chart{Name: or(v.Chart, "vllm"), Version: or(v.ChartVersion, "1.0.0")},
				Requires: catalog.Requires{GPUs: orInt(v.GPUs, 1)},
			})
		}
		im.Versions = []catalog.IndexVersion{iv}
		idx.Models = append(idx.Models, im)
	}
	return idx
}

func aggregateServer(t *testing.T, noConfig bool, cats []preparedCat) *httptest.Server {
	t.Helper()
	cfg := testConfig("agg")
	if noConfig {
		cfg.Catalog = ""
	}
	probe := cluster.Fake{Maps: map[string]map[string]string{
		"swiss/site-profile": {"profile.yaml": profileYAML + catalogsYAML(cats)},
	}}
	s := New(cfg, probe, discardLogger(), "test")
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)
	return srv
}

func catalogsYAML(cats []preparedCat) string {
	if len(cats) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("catalogs:\n")
	for _, c := range cats {
		fmt.Fprintf(&b, "  - name: %s\n    url: %s\n", c.name, strconv.Quote(c.url))
		if c.schema != "" {
			fmt.Fprintf(&b, "    schemaVersion: %s\n", c.schema)
		}
		if c.isDefault {
			b.WriteString("    default: true\n")
		}
	}
	return b.String()
}

func getBody(t *testing.T, srv *httptest.Server, path string) (int, map[string]any, []byte) {
	t.Helper()
	resp, err := http.Get(srv.URL + path)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatalf("%s: not JSON (%d): %s", path, resp.StatusCode, b)
	}
	return resp.StatusCode, out, b
}

func modelNames(raw []any) []string {
	out := make([]string, len(raw))
	for i, m := range raw {
		out[i] = str(m.(map[string]any)["name"])
	}
	return out
}

func stringList(v any) []string {
	if v == nil {
		return nil
	}
	raw := v.([]any)
	out := make([]string, len(raw))
	for i, s := range raw {
		out[i] = s.(string)
	}
	return out
}

func str(v any) string {
	s, _ := v.(string)
	return s
}

func num(v any) float64 {
	f, _ := v.(float64)
	return f
}

func or(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

func orInt(n, def int) int {
	if n == 0 {
		return def
	}
	return n
}

// Copies are taken before catalog is set, including slices hanging off the model.
func TestMergeModelsCopiesBeforeTagging(t *testing.T) {
	products := []string{"A100"}
	variants := []catalog.ModelVariant{{
		ID: "tp1", Version: "1", Digest: "d", Engine: "vllm",
		Requires: catalog.Requires{GPUs: 1, GPUProduct: products},
	}}
	work := []catalog.IndexWorkload{{Name: "short", Uplift: 1}}
	tuning := []catalog.Tuning{{
		Baseline:  catalog.VariantRef{ID: "tp1", Version: "1"},
		Optimized: catalog.VariantRef{ID: "tp2", Version: "1"},
		Workloads: work,
	}}
	tags := []string{"chat"}
	first := catalog.Model{
		Name: "qwen", DisplayName: "Q", Source: catalog.IndexSource{HF: "org/qwen", Revision: "r1"},
		DefaultVariant: "tp1", Tags: tags, Variants: variants, Tuning: tuning,
	}
	second := catalog.Model{
		Name: "qwen-b", DisplayName: "Later", Source: catalog.IndexSource{HF: "org/qwen", Revision: "r2"},
		DefaultVariant: "tp9",
		Variants:       []catalog.ModelVariant{{ID: "tp9", Version: "2", Digest: "e", Engine: "sglang"}},
	}
	in := []namedModels{{name: "up", models: []catalog.Model{first}}, {name: "mirror", models: []catalog.Model{second}}}
	got := mergeModels(in)
	if len(got) != 1 || len(got[0].Variants) != 2 || got[0].Variants[0].Catalog != "up" || got[0].Variants[1].Catalog != "mirror" {
		t.Fatalf("merged variants = %+v", got[0].Variants)
	}
	if got[0].DisplayName != "Q" || got[0].DefaultVariant != "tp1" || got[0].Source.Revision != "r1" || len(got[0].Tuning) != 1 {
		t.Fatalf("model fields = %+v", got[0])
	}
	got[0].Variants[0].Catalog = "mutated"
	got[0].Variants[0].Requires.GPUProduct[0] = "H100"
	got[0].Tags[0] = "mutated"
	got[0].Tuning[0].Workloads[0].Name = "mutated"
	if variants[0].Catalog != "" || products[0] != "A100" || tags[0] != "chat" || work[0].Name != "short" {
		t.Fatalf("input mutated: catalog=%q product=%s tag=%s work=%s", variants[0].Catalog, products[0], tags[0], work[0].Name)
	}
	again := mergeModels(in)
	if len(again) != 1 || len(again[0].Variants) != 2 || again[0].Variants[0].Catalog != "up" {
		t.Fatalf("second merge = %+v", again[0].Variants)
	}
}
