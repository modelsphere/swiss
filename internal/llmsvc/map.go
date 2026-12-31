package llmsvc

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/modelsphere/swiss/internal/plan"
	"github.com/modelsphere/swiss/internal/values"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// ErrChartPath and ErrChartRepo are the plans llmsvc refuses before a write.
// Apply maps both to 400; anything else FromPlan returns is a server error.
var (
	ErrChartPath = errors.New("a chartPath plan cannot use llmsvc: the operator has no path")
	ErrChartRepo = errors.New("llmsvc requires a chart repo")
)

// FromPlan maps a plan onto an LLMService. Empty layers are omitted.
// createNamespace and the helmfile are not carried: swiss creates the namespace,
// and the operator does not run helmfile.
func FromPlan(p *plan.Plan, action, note string) (*unstructured.Unstructured, error) {
	if p == nil {
		return nil, fmt.Errorf("nil plan")
	}
	if p.Chart.Repo == "" {
		if p.Chart.Path != "" {
			return nil, ErrChartPath
		}
		return nil, ErrChartRepo
	}

	var layers []Layer
	for _, name := range p.OrderedLayers() {
		tree := p.Layers[name]
		if len(tree) == 0 {
			continue
		}
		layers = append(layers, Layer{Name: name, Values: tree})
	}

	obj := &LLMService{
		Spec: Spec{
			Chart: ChartSpec{
				Name:    p.Chart.Name,
				Repo:    p.Chart.Repo,
				Version: p.Chart.Version,
			},
			Layers: layers,
			Model:  modelFromPlan(p),
		},
	}
	obj.APIVersion = APIVersion
	obj.Kind = Kind
	obj.Name = p.Release.Name
	obj.Namespace = p.Release.Namespace
	obj.Annotations = annotations(p, action, note)
	return ToUnstructured(obj)
}

func modelFromPlan(p *plan.Plan) *ModelSpec {
	m := ModelSpec{
		Name:    p.Source.Model,
		Version: p.Source.Version,
		Variant: p.Source.Variant,
		HF:      p.Source.HF,
		Engine:  p.Engine,
	}
	if m == (ModelSpec{}) {
		return nil
	}
	return &m
}

func annotations(p *plan.Plan, action, note string) map[string]string {
	ann := map[string]string{}
	maps.Copy(ann, p.AdditionalAnnotations)
	put := func(k, v string) {
		if v != "" {
			ann[k] = v
		}
	}
	put(AnnPlanHash, p.Hash)
	put(AnnCatalog, p.Source.Catalog)
	put(AnnCatalogName, p.Source.CatalogName)
	put(AnnCatalogRef, p.Source.Ref)
	put(AnnCatalogSchema, catalogSchema(p))
	put(AnnEntryDigest, p.Source.Digest)
	put(AnnProfile, p.Profile)
	put(AnnAction, action)
	put(AnnNote, note)
	if len(ann) == 0 {
		return nil
	}
	return ann
}

// catalogSchema is the catalog repo's schema version. A plan records v2 on
// Source.Schema and leaves v1 absent, so the annotation spells both.
func catalogSchema(p *plan.Plan) string {
	if p.Source.Schema == "v2" {
		return "v2"
	}
	return "v1"
}

// schemaFromAnnotation is the inverse. Source.Schema stores v2 only; v1 is
// the absent value compose writes, so the annotation's "v1" reads back as "".
func schemaFromAnnotation(s string) string {
	if s == "v2" {
		return "v2"
	}
	return ""
}

// IsExternal reports an LLMService swiss did not write: none of its annotations
// are under swiss.modelsphere.dev/. Operator annotations do not count.
func IsExternal(u *unstructured.Unstructured) bool {
	if u == nil {
		return true
	}
	for k := range u.GetAnnotations() {
		if strings.HasPrefix(k, SwissAnnotationPrefix) {
			return false
		}
	}
	return true
}

func isCanonicalLayerOrder(order []string) bool {
	prev := -1
	for _, name := range order {
		idx := slices.Index(plan.Layers, name)
		if idx <= prev {
			return false
		}
		prev = idx
	}
	return true
}

// ToPlan is the inverse of FromPlan. The hash is computed over the live spec;
// a stale plan-hash annotation is EditedInPlace and does not fail the read.
// The helmfile is regenerated the way compose does.
func ToPlan(u *unstructured.Unstructured) (*plan.Plan, error) {
	if u == nil {
		return nil, fmt.Errorf("nil object")
	}
	obj, err := FromUnstructured(u)
	if err != nil {
		return nil, err
	}

	layers := map[string]values.Tree{}
	var order []string
	for _, layer := range obj.Spec.Layers {
		if layer.Name == "" || len(layer.Values) == 0 {
			continue
		}
		tree, err := copyValues(layer.Values)
		if err != nil {
			return nil, fmt.Errorf("layer %s: %w", layer.Name, err)
		}
		if _, exists := layers[layer.Name]; !exists {
			order = append(order, layer.Name)
		}
		layers[layer.Name] = tree
	}
	if len(layers) == 0 {
		layers = nil
		order = nil
	}

	ann := u.GetAnnotations()
	p := &plan.Plan{
		APIVersion: plan.APIVersion,
		Release:    plan.Release{Name: u.GetName(), Namespace: u.GetNamespace()},
		Source: plan.SourceRef{
			Catalog:     ann[AnnCatalog],
			CatalogName: ann[AnnCatalogName],
			Ref:         ann[AnnCatalogRef],
			Digest:      ann[AnnEntryDigest],
			Schema:      schemaFromAnnotation(ann[AnnCatalogSchema]),
		},
		Chart: plan.ChartRef{
			Name:    obj.Spec.Chart.Name,
			Version: obj.Spec.Chart.Version,
			Repo:    obj.Spec.Chart.Repo,
		},
		Profile: ann[AnnProfile],
		Layers:  layers,
	}
	if !isCanonicalLayerOrder(order) {
		p.LayerOrder = order
	}
	if m := obj.Spec.Model; m != nil {
		p.Source.Model = m.Name
		p.Source.Version = m.Version
		p.Source.Variant = m.Variant
		p.Source.HF = m.HF
		p.Engine = m.Engine
	}
	// AnnInputs is opaque. Anything else on the object stays off the plan.
	if raw, ok := ann[AnnInputs]; ok {
		p.AdditionalAnnotations = map[string]string{AnnInputs: raw}
	}

	if err := p.ComputeHash(); err != nil {
		return nil, err
	}
	if doc, err := p.RenderHelmfile(""); err == nil {
		p.Helmfile = doc
	}
	return p, nil
}

// EditedInPlace reports a plan-hash annotation that does not match the live spec.
// No annotation, including an external LLMService, is false.
func EditedInPlace(u *unstructured.Unstructured, p *plan.Plan) bool {
	h := u.GetAnnotations()[AnnPlanHash]
	return h != "" && h != p.Hash
}

// copyValues detaches a layer from the unstructured object. JSON is the form
// the plan hash is computed over, so the copy stays hash-stable.
func copyValues(t values.Tree) (values.Tree, error) {
	if len(t) == 0 {
		return nil, nil
	}
	b, err := json.Marshal(t)
	if err != nil {
		return nil, err
	}
	var out values.Tree
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, err
	}
	return out, nil
}
