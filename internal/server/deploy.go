package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/modelsphere/swiss/internal/catalog"
	"github.com/modelsphere/swiss/internal/chart"

	"github.com/modelsphere/swiss/internal/cluster"
	"github.com/modelsphere/swiss/internal/compose"
	"github.com/modelsphere/swiss/internal/exec"
	"github.com/modelsphere/swiss/internal/gpu"
	"github.com/modelsphere/swiss/internal/llmsvc"
	"github.com/modelsphere/swiss/internal/modelkey"
	"github.com/modelsphere/swiss/internal/plan"
	"github.com/modelsphere/swiss/internal/store"
	"github.com/modelsphere/swiss/internal/values"
	"gopkg.in/yaml.v3"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
)

type planRequest struct {
	// FromRelease recomposes a deployed release. Overrides replace its form
	// layer; with none, the stored form layer is kept. Model and variant come
	// from its plan, and only the catalog layer moves.
	FromRelease string `json:"fromRelease,omitempty"`
	ReuseSource bool   `json:"reuseSource,omitempty"`
	// Catalog names the configured catalog to compose from. Required when the
	// site lists several. An upgrade naming none stays on the one its release
	// came from; naming another moves the release there, same model id.
	Catalog   string `json:"catalog,omitempty"`
	Model     string `json:"model"`
	Version   string `json:"version,omitempty"`
	Variant   string `json:"variant,omitempty"`
	Release   string `json:"release,omitempty"`
	Namespace string `json:"namespace,omitempty"`
	// ServiceID is the identity modelRoute, sloRequirement and the scaler all
	// key off, and LocalPath overrides the site's path template. Both are form
	// values; they are named here rather than left to Overrides because a
	// deploy form should not have to know the key path.
	ServiceID     string `json:"serviceId,omitempty"`
	LocalPath     string `json:"localPath,omitempty"`
	ModelAffinity string `json:"modelAffinity,omitempty"`
	// GPUProducts narrows the deploy to these accelerator products, any one of
	// which will do. Named here rather than left to Overrides because the node
	// label they match on depends on the variant's vendor, which is the
	// catalog's business and not the form's.
	GPUProducts []string `json:"gpuProducts,omitempty"`
	// ForceGPUProducts accepts gpuProducts the variant's catalog entry does not
	// list, provided each one is on this cluster under the resource the variant's
	// own products resolve to.
	// The variant's GPU count, image and values are used unchanged.
	ForceGPUProducts bool `json:"forceGpuProducts,omitempty"`
	// GPUResource picks the extended resource to request among those the site
	// profile's nodes.gpus lists for the variant's vendor, in place of the one
	// its products' nodes report or the vendor's default. An upgrade sending
	// no form keeps the resource the release runs on.
	GPUResource string      `json:"gpuResource,omitempty"`
	Overrides   values.Tree `json:"overrides,omitempty"`
	// OverridesYAML is the advanced section: a values fragment typed by hand.
	// Parsed here rather than in the browser so there is one parser, and the
	// ownership check still decides what it may contain.
	OverridesYAML string `json:"overridesYAML,omitempty"`
	// EditsYAML is the plan editor: applied after every layer, exempt from
	// ownership, and labelled "edit" wherever the plan is shown.
	EditsYAML string `json:"editsYAML,omitempty"`
	// CreateNamespace composes helmfile's createNamespace into the plan, on top
	// of the site profile's own setting. helm is what creates the namespace;
	// this is where the plan says so.
	//
	// Deprecated: applyFlags.createNamespace on the install.
	CreateNamespace bool `json:"createNamespace,omitempty"`
	// ChartVersion must fall in the variant's chart.version. Empty resolves as
	// chart.Resolve does.
	ChartVersion string `json:"chartVersion,omitempty"`
	// AdditionalAnnotations are client-owned annotations. Nil means the field
	// was omitted: an upgrade or reuseSource keeps the release's. An empty
	// map clears them. Only allowlisted keys are accepted.
	AdditionalAnnotations map[string]string `json:"additionalAnnotations,omitempty"`

	// Set by carryForward, never by the caller.
	runningChart plan.ChartRef
	movedFrom    *plan.Plan
	// autoscale is the live replicaCount layer, copied while the previous plan
	// is autoscaling and the new form keeps the rule. Unexported so a request
	// body cannot set it.
	autoscale values.Tree
}

type applyRequest struct {
	PlanHash string `json:"planHash"`
	// ExpectRevision is the lock the diff handed back. Zero asserts nothing,
	// which is what an apply that skipped the diff sends.
	//
	// DiffResult.revision carries the live helm revision on helm, or
	// metadata.generation on llmsvc. Annotation-only writes do not bump
	// metadata.generation, so they are intentionally outside this lock.
	ExpectRevision int `json:"expectRevision,omitempty"`
	// Note is why this is being applied, in the operator's own words. Optional,
	// recorded in the audit log and beside the release, and read by nothing --
	// a diff says what changed, and only a person can say why.
	Note string `json:"note,omitempty"`
	// ForceConflicts lets the upgrade take fields another manager owns, which
	// is what a hand `kubectl edit` leaves behind. Per apply, never stored in
	// the plan -- see exec.ApplyOptions.
	//
	// Deprecated: applyFlags.forceConflicts, which wins when sent.
	ForceConflicts bool       `json:"forceConflicts,omitempty"`
	ApplyFlags     applyFlags `json:"applyFlags,omitempty"`
	// ApplyWith is a new install's backend, helm or llmsvc; empty is the site
	// profile's. An existing release keeps its own.
	ApplyWith string `json:"applyWith,omitempty"`
}

// applyFlags are per-request options for diff, install and apply, never stored
// in the plan. Each endpoint takes the ones that apply to it and ignores the rest.
type applyFlags struct {
	SkipSchemaValidation bool `json:"skipSchemaValidation,omitempty"`
	// A pointer so that a false sent here overrides the deprecated top-level
	// forceConflicts.
	ForceConflicts  *bool `json:"forceConflicts,omitempty"`
	CreateNamespace bool  `json:"createNamespace,omitempty"`
}

// opts is what an install (or, without createNamespace, an upgrade) takes from
// the request.
func (req applyRequest) opts(mode exec.Mode) applyOpts {
	o := applyOpts{
		ExpectRevision:       req.ExpectRevision,
		Action:               actionName(mode),
		Note:                 req.Note,
		ForceConflicts:       req.ForceConflicts,
		SkipSchemaValidation: req.ApplyFlags.SkipSchemaValidation,
	}
	if f := req.ApplyFlags.ForceConflicts; f != nil {
		o.ForceConflicts = *f
	}
	// An upgrade's namespace exists already.
	if mode == exec.Install {
		o.CreateNamespace = req.ApplyFlags.CreateNamespace
	}
	return o
}

func (s *Server) handlePlan(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := contextWithTimeout(r, 30*time.Second)
	defer cancel()

	var req planRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	p, err := s.compose(ctx, req)
	if err != nil {
		code := http.StatusBadRequest
		if errors.As(err, new(*chart.ListError)) || errors.As(err, new(*gpuInventoryError)) {
			code = http.StatusBadGateway
		}
		writeError(w, code, err.Error())
		return
	}
	if s.store != nil {
		if err := s.store.PutPlan(ctx, p); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	writeJSON(w, http.StatusOK, p)
}

func (s *Server) compose(ctx context.Context, req planRequest) (*plan.Plan, error) {
	switch req.ModelAffinity {
	case "", "off", "required", "preferred":
	default:
		return nil, fmt.Errorf("modelAffinity %q is not off, required or preferred", req.ModelAffinity)
	}
	if err := llmsvc.CheckAdditionalAnnotations(req.AdditionalAnnotations); err != nil {
		return nil, err
	}
	if req.ReuseSource {
		return s.composeLive(ctx, req)
	}
	if req.FromRelease != "" {
		var err error
		if req, err = s.carryForward(ctx, req); err != nil {
			return nil, err
		}
	}
	if req.Model == "" {
		return nil, fmt.Errorf("model is required")
	}
	cat, repo, err := s.Catalog(ctx, req.Catalog)
	if err != nil {
		return nil, err
	}
	resolved, err := cat.Resolve(ctx, req.Model, req.Variant, req.Version)
	if err != nil {
		return nil, err
	}
	v := resolved.Variant
	if req.movedFrom != nil {
		if err := s.checkMove(ctx, req.movedFrom, repo.Name, resolved); err != nil {
			return nil, err
		}
	}
	warnings, err := s.checkGPUProducts(ctx, v, req.GPUProducts, req.ForceGPUProducts)
	if err != nil {
		return nil, err
	}
	prof, err := s.Profile(ctx)
	if err != nil {
		return nil, err
	}
	chartVersion, err := s.resolveChart(ctx, prof, v.Chart, req.ChartVersion, req.runningChart)
	if err != nil {
		return nil, err
	}
	// The release is named after the service by default: serviceId is the
	// identity the route, the scaler and the SLO all carry, and a release under
	// a different name is one more name for the same thing.
	release := req.Release
	if release == "" {
		release = req.ServiceID
	}
	if release == "" {
		release = resolved.Model
	}

	overrides := values.Tree{}
	if req.OverridesYAML != "" {
		var extra values.Tree
		if err := yaml.Unmarshal([]byte(req.OverridesYAML), &extra); err != nil {
			return nil, fmt.Errorf("advanced overrides: %w", err)
		}
		values.Merge(overrides, extra, values.LayerForm, nil)
	}
	values.Merge(overrides, req.Overrides, values.LayerForm, nil)
	if req.ServiceID != "" {
		if err := values.Set(overrides, "serviceId", req.ServiceID); err != nil {
			return nil, err
		}
	}
	if req.LocalPath != "" {
		if err := values.Set(overrides, "model.localPath", req.LocalPath); err != nil {
			return nil, err
		}
	}
	// The products a deploy names narrow the variant's; either decides the
	// resource requested and the nodes it may land on.
	products, asked := req.GPUProducts, len(req.GPUProducts) > 0
	if !asked {
		products = v.Requires.GPUProduct
	}
	gpus := prof.Nodes.GPUTable()
	gpuRes, resWarnings, err := req.GPUResource, []string(nil), checkPickedResource(gpus, v.Requires, req.GPUResource)
	if gpuRes == "" {
		gpuRes, resWarnings, err = s.gpuResource(ctx, gpus, v.Requires, products)
	}
	if err != nil {
		return nil, err
	}
	if asked {
		if err := s.checkVariantResource(ctx, gpus, v, products, req.ForceGPUProducts, gpuRes); err != nil {
			return nil, err
		}
	}
	warnings = append(warnings, resWarnings...)
	// Affinity rather than nodeSelector: nodeSelector ANDs its labels, so it
	// cannot say "any of these products". Set at the nodeSelectorTerms path so a
	// preferred rule sitting beside it survives.
	var catalogTerms []any
	if len(products) > 0 && (asked || v.Requires.GPUs > 0) {
		terms := gpuProductTerms(gpus, gpuRes, products)
		switch {
		case len(terms) == 0 && asked:
			return nil, fmt.Errorf("no node label to match GPU products on for %s -- list it with a labelKey in the site profile's nodes.gpus", gpuRes)
		case len(terms) == 0:
			warnings = append(warnings, fmt.Sprintf("no node label to match GPU products %s on for %s, so the deploy is not pinned to them -- list it with a labelKey in the site profile's nodes.gpus", strings.Join(products, ", "), gpuRes))
		case asked:
			// ANDed into the form's own terms rather than over them, so a term it set still holds.
			const path = "affinity.nodeAffinity.requiredDuringSchedulingIgnoredDuringExecution.nodeSelectorTerms"
			have, _ := values.Get(overrides, path)
			list, _ := have.([]any)
			if err := values.Set(overrides, path, compose.AndTerms(list, terms)); err != nil {
				return nil, err
			}
		default:
			catalogTerms = terms
		}
	}
	// The scaler owns the replica count, so a fixed count cannot ride along
	// beside it: helm renders both and the scaler wins at a time nobody chose.
	// Enforced here rather than in the form, so an upgrade carrying an older
	// plan forward cannot resurrect one either.
	if v, ok := values.Get(overrides, "scaler.enabled"); ok {
		if on, _ := v.(bool); on {
			delete(overrides, "replicaCount")
		}
	}

	var edits values.Tree
	if req.EditsYAML != "" {
		if err := yaml.Unmarshal([]byte(req.EditsYAML), &edits); err != nil {
			return nil, fmt.Errorf("plan edits: %w", err)
		}
	}

	affinity := req.ModelAffinity
	if affinity == "" {
		affinity = prof.Model.Affinity
	}
	var modelTerms, modelPreferred []any
	var modelLabel string
	if affinity == "required" || affinity == "preferred" {
		localPath, set := values.Get(overrides, "model.localPath")
		if !set {
			if resolved.Source.HF != "" {
				localPath, err = prof.LocalPath(resolved.Source.HF, resolved.Model)
				if err != nil {
					return nil, err
				}
			} else {
				localPath, _ = values.Get(v.Values, "model.localPath")
			}
		}
		path, ok := localPath.(string)
		if !ok {
			return nil, fmt.Errorf("model affinity requires a string model.localPath")
		}
		key, _, _, mapped := modelkey.FromLocalPath(path, prof.Model.ModelRootDirs())
		if path == "" || !mapped {
			return nil, fmt.Errorf("model affinity cannot map localPath %q to model.rootDirs %v", path, prof.Model.ModelRootDirs())
		}
		modelLabel = modelkey.FullKey(prof.Model.LabelPrefix, key)
		term := values.Tree{"matchExpressions": []any{inExpr(modelLabel, []any{"ready"})}}
		if affinity == "required" {
			modelTerms = []any{term}
		} else {
			modelPreferred = []any{values.Tree{"weight": 100, "preference": term}}
		}
	}

	p, err := compose.Compose(compose.Input{
		Catalog:                cat.Source(),
		CatalogName:            repo.Name,
		Ref:                    cat.Ref(),
		Schema:                 cat.Schema(),
		Resolved:               resolved,
		ChartVersion:           chartVersion,
		Profile:                *prof,
		Release:                release,
		Namespace:              req.Namespace,
		Overrides:              overrides,
		Edits:                  edits,
		CreateNamespace:        req.CreateNamespace,
		Autoscale:              req.autoscale,
		GPUResource:            gpuRes,
		GPUNodeSelectorTerms:   catalogTerms,
		ModelNodeSelectorTerms: modelTerms,
		ModelPreferredTerms:    modelPreferred,
	})
	if err != nil {
		return nil, err
	}
	// The carried layer belongs only on a plan that is itself autoscaling. An
	// upgrade can leave PD through its edits or a non-PD variant, which the
	// form alone does not show; left in place, the layer would win over the
	// operator's replicaCount on a plan the loop never touches.
	if _, ok := p.Layers[values.LayerAutoscale]; ok && !autoscaleOn(p) {
		delete(p.Layers, values.LayerAutoscale)
		if err := p.ComputeHash(); err != nil {
			return nil, err
		}
	}
	p.AdditionalAnnotations = maps.Clone(req.AdditionalAnnotations)
	if modelLabel != "" {
		p.ModelPlacement = &plan.ModelPlacement{Mode: affinity, LabelKey: modelLabel}
		if warning := s.modelPreflight(ctx, modelLabel, gpus, gpuRes, products, asked || v.Requires.GPUs > 0, v.Requires.NodesOrDefault()); warning != "" {
			warnings = append(warnings, warning)
		}
	}
	p.Warnings = warnings
	return p, nil
}

// carryForward fills a request from a release's last plan, so an upgrade keeps
// the deploy inputs and moves only the model version. It needs no database: the
// whole plan sits beside the release.
func (s *Server) carryForward(ctx context.Context, req planRequest) (planRequest, error) {
	prev, err := s.currentPlan(ctx, req.Namespace, req.FromRelease)
	if err != nil {
		return req, err
	}
	// Release and namespace come from the previous plan and are not overridable.
	// They identify the release being upgraded; changing them does not rename
	// anything, it installs a second release beside the first.
	// Naming no catalog stays on the release's own; naming another moves it
	// there, gated in compose by checkMove once the target entry is known.
	own, ownErr := s.ReleaseCatalog(ctx, prev.Source.CatalogName, prev.Source.Catalog)
	catalogName := req.Catalog
	var movedFrom *plan.Plan
	switch {
	case catalogName == "":
		if ownErr != nil {
			return req, fmt.Errorf("cannot upgrade %s: %w", prev.Release.Name, ownErr)
		}
		catalogName = own.Name
	case ownErr != nil || own.Name != catalogName:
		movedFrom = prev
	}
	form := prev.Layers[values.LayerForm]
	if len(req.Overrides) > 0 {
		form = req.Overrides
	}
	form, err = withoutModelPlacement(form, prev.ModelPlacement)
	if err != nil {
		return req, err
	}
	out := planRequest{
		Catalog:       catalogName,
		Model:         prev.Source.Model,
		Version:       req.Version,
		Variant:       prev.Source.Variant,
		Release:       prev.Release.Name,
		Namespace:     prev.Release.Namespace,
		Overrides:     form,
		ChartVersion:  req.ChartVersion,
		runningChart:  prev.Chart,
		movedFrom:     movedFrom,
		GPUResource:   req.GPUResource,
		ModelAffinity: req.ModelAffinity,
		LocalPath:     req.LocalPath,
	}
	if req.AdditionalAnnotations == nil {
		out.AdditionalAnnotations = prev.AdditionalAnnotations
	} else {
		out.AdditionalAnnotations = req.AdditionalAnnotations
	}
	if req.Variant != "" {
		out.Variant = req.Variant
	}

	// A request carrying the form carries all of it. `swiss upgrade` and the
	// version picker send no overrides and mean "move the catalog, keep every
	// setting"; the upgrade form sends the whole form and is authoritative.
	//
	// The form request replaces the previous form layer exactly, so clearing
	// an input or a variant dropping a key really removes it. The web builds
	// the form from the previous form layer, so keys with no form field
	// survive. Edits do replace: the form shows them, so an empty box means
	// the operator emptied it.
	if len(req.Overrides) == 0 {
		if edits := prev.Layers[values.LayerEdit]; len(edits) > 0 {
			out.EditsYAML = mustYAML(edits)
		}
		if out.GPUResource == "" {
			res, _ := values.Get(prev.Layers[values.LayerDerived], "model.gpuResource")
			out.GPUResource, _ = res.(string)
		}
		return s.withAutoscale(prev, out), nil
	}
	out.EditsYAML = req.EditsYAML
	// The replaced form layer drops serviceId; keep the deployed one.
	out.ServiceID = serviceIDOf(prev)
	// serviceId is identity, not a setting: the route, the scaler and the SLO
	// are all named after it. Changing it on an upgrade renames none of them --
	// helm renders a new set under the new name and orphans the old ones, on a
	// release that keeps its name either way. Refused rather than ignored, so a
	// caller that meant it learns that a new service is a new deploy.
	if req.ServiceID != "" && req.ServiceID != serviceIDOf(prev) {
		return req, fmt.Errorf(
			"serviceId cannot change on an upgrade: %s is deployed as %q, not %q -- deploy a new release to run a second service",
			prev.Release.Name, serviceIDOf(prev), req.ServiceID)
	}
	if req.LocalPath != "" {
		out.LocalPath = req.LocalPath
	}
	if len(req.GPUProducts) > 0 {
		out.GPUProducts = req.GPUProducts
		out.ForceGPUProducts = req.ForceGPUProducts
	}
	return s.withAutoscale(prev, out), nil
}

// withAutoscale copies the live autoscale layer onto an upgrade while the
// previous plan is autoscaling. Compose drops it again when the plan it builds
// is not autoscaling, so replicaCount falls back to form and edit.
func (s *Server) withAutoscale(prev *plan.Plan, out planRequest) planRequest {
	if prev == nil || !autoscaleOn(prev) {
		return out
	}
	layer := prev.Layers[values.LayerAutoscale]
	if len(layer) == 0 {
		return out
	}
	out.autoscale = cloneTree(layer)
	return out
}

// checkMove refuses a cross-catalog upgrade that would put another model, or the
// same one on another engine, behind the release's existing serviceId and route.
// Model ids are only unique within a catalog; HF is the identity across them.
func (s *Server) checkMove(ctx context.Context, prev *plan.Plan, to string, r catalog.Resolved) error {
	refuse := func(format string, args ...any) error {
		return fmt.Errorf("cannot move %s to catalog %q: %s -- deploy a new release instead", prev.Release.Name, to, fmt.Sprintf(format, args...))
	}
	hf := prev.Source.HF
	if hf == "" {
		var err error
		if hf, err = s.recordedHF(ctx, prev); err != nil {
			return refuse("its plan predates recording the model's HF repo, and its own catalog could not supply it (%v)", err)
		}
	}
	if r.Source.HF != hf {
		return refuse("%s there is %s, not %s, so it is a different model", r.Model, r.Source.HF, hf)
	}
	if r.Variant.Engine != prev.Engine {
		return refuse("variant %s runs on %s there, not %s", r.Variant.ID, r.Variant.Engine, prev.Engine)
	}
	return nil
}

// gpuInventoryError is a forced GPU product that could not be checked because
// the node list was unreadable: the cluster's failure, not the request's.
type gpuInventoryError struct{ err error }

func (e *gpuInventoryError) Error() string {
	return "forceGpuProducts: cannot read this cluster's GPU products to check against: " + e.err.Error()
}

func (e *gpuInventoryError) Unwrap() error { return e.err }

// clusterProducts is every GPU product on the cluster.
func clusterProducts(nodes []cluster.Node) map[string]bool {
	out := map[string]bool{}
	for _, n := range nodes {
		if n.GPUProduct != "" {
			out[n.GPUProduct] = true
		}
	}
	return out
}

// gpuResource is the extended resource a variant's pods request: the one
// inventory reports for nodes carrying its products, else the vendor's default
// in the site's GPU table.
// Unreadable nodes, or (outside nvidia, whose resource is universal) none
// reporting a resource for the products, fall back with a warning rather
// than fail the plan.
func (s *Server) gpuResource(ctx context.Context, gpus gpu.Table, r catalog.Requires, products []string) (string, []string, error) {
	def := gpus.Default(r.VendorOrDefault())
	switch {
	case r.GPUs == 0:
		return def, nil, nil
	case def == "":
		return "", nil, fmt.Errorf("the site profile's nodes.gpus lists no resource for vendor %s", r.VendorOrDefault())
	case len(products) == 0:
		return def, nil, nil
	}
	nodes, err := s.nodes(ctx)
	if err != nil {
		return def, []string{fmt.Sprintf("cannot read this cluster's GPU inventory (%v); requesting %s, the %s default", err, def, r.VendorOrDefault())}, nil
	}
	res, found, err := inventoryResource(nodes, products)
	if err != nil {
		return "", nil, err
	}
	if !found || res == "" {
		if r.VendorOrDefault() == "nvidia" {
			return def, nil, nil
		}
		return def, []string{fmt.Sprintf("no node in this cluster's GPU inventory reports a resource for %s; requesting %s, the %s default (nodes advertising only another resource need it listed in the site profile's nodes.gpus)", strings.Join(products, ", "), def, r.VendorOrDefault())}, nil
	}
	return res, nil, nil
}

// checkVariantResource refuses requested products whose resource is not the
// one the variant targets: requires is the hardware its image and args are
// built for, so a deploy may swap products only within that resource. Products
// the catalog lists only narrow the variant and are not checked; the guard
// covers forced products and products named for a variant that lists none.
func (s *Server) checkVariantResource(ctx context.Context, gpus gpu.Table, v catalog.Variant, products []string, force bool, res string) error {
	r := v.Requires
	if r.GPUs == 0 {
		return nil
	}
	listed := len(r.GPUProduct) > 0
	widens := !listed
	for _, p := range products {
		if !slices.Contains(r.GPUProduct, p) {
			widens = true
		}
	}
	if !widens {
		return nil
	}
	var nodes []cluster.Node
	if listed {
		var err error
		if nodes, err = s.nodes(ctx); err != nil {
			// The requested resource fell back to the vendor's as well, and
			// forced products already needed the inventory to get here.
			nodes = nil
		}
	}
	want := variantResources(nodes, gpus, r)
	if slices.Contains(want, res) {
		return nil
	}
	field, from := "gpuProducts", "the "+r.VendorOrDefault()+" default"
	if force {
		field = "forceGpuProducts"
	}
	if listed {
		from = "requires.gpuProduct " + strings.Join(r.GPUProduct, ", ")
	}
	return fmt.Errorf("%s: GPU products %s request %s, but variant %s targets %s (from %s) -- its image and args are built for that hardware",
		field, strings.Join(products, ", "), res, v.ID, strings.Join(want, " or "), from)
}

// checkPickedResource refuses a deploy's gpuResource the site does not list
// under the variant's vendor. Empty is no pick.
func checkPickedResource(gpus gpu.Table, r catalog.Requires, res string) error {
	if res == "" {
		return nil
	}
	if r.GPUs == 0 {
		return fmt.Errorf("gpuResource %s: the variant requests no GPUs", res)
	}
	g, ok := gpus.Lookup(res)
	switch {
	case !ok:
		return fmt.Errorf("gpuResource %s is not in the site profile's nodes.gpus", res)
	case g.Vendor != r.VendorOrDefault():
		return fmt.Errorf("gpuResource %s is a %s resource, but the variant is built for %s", res, g.Vendor, r.VendorOrDefault())
	}
	return nil
}

// variantResources is the resource the variant's own products resolve to on
// this cluster: what nodes carrying requires.gpuProduct report, else, when none
// carries one or records a resource (or it lists none), the vendor's default.
func variantResources(nodes []cluster.Node, gpus gpu.Table, r catalog.Requires) []string {
	var out []string
	for _, n := range nodes {
		if n.GPUProduct != "" && n.GPUResource != "" && slices.Contains(r.GPUProduct, n.GPUProduct) && !slices.Contains(out, n.GPUResource) {
			out = append(out, n.GPUResource)
		}
	}
	if len(out) == 0 {
		return []string{gpus.Default(r.VendorOrDefault())}
	}
	slices.Sort(out)
	return out
}

// inventoryResource is the one resource the nodes carrying products report.
// found is whether any node carries one; res is empty when none of those
// nodes recorded a resource. Two resources are refused: a pod requests one,
// so which products it may land on would be decided by the scheduler.
func inventoryResource(nodes []cluster.Node, products []string) (res string, found bool, err error) {
	by := map[string][]string{}
	for _, n := range nodes {
		if n.GPUProduct == "" || !slices.Contains(products, n.GPUProduct) {
			continue
		}
		found = true
		if n.GPUResource != "" && !slices.Contains(by[n.GPUResource], n.GPUProduct) {
			by[n.GPUResource] = append(by[n.GPUResource], n.GPUProduct)
		}
	}
	switch len(by) {
	case 0:
		return "", found, nil
	case 1:
		for res := range by {
			return res, true, nil
		}
	}
	var each []string
	for _, res := range slices.Sorted(maps.Keys(by)) {
		slices.Sort(by[res])
		each = append(each, fmt.Sprintf("%s as %s", strings.Join(by[res], ", "), res))
	}
	return "", true, fmt.Errorf("GPU products %s are on this cluster under different resources (%s) -- pass gpuProducts naming only products under one of them", strings.Join(products, ", "), strings.Join(each, "; "))
}

// gpuProductTerms is one term: res's labelKey in any value naming one of
// products. Nil when the table has no label for res.
func gpuProductTerms(gpus gpu.Table, res string, products []string) []any {
	g, ok := gpus.Lookup(res)
	if !ok || g.LabelKey == "" {
		return nil
	}
	var vals []any
	for _, p := range products {
		for _, v := range g.Values(p) {
			if !slices.Contains(vals, any(v)) {
				vals = append(vals, v)
			}
		}
	}
	return []any{values.Tree{"matchExpressions": []any{inExpr(g.LabelKey, vals)}}}
}

func inExpr(key string, vals []any) values.Tree {
	return values.Tree{"key": key, "operator": "In", "values": vals}
}

// checkGPUProducts refuses requested products the variant does not list, unless
// forced; a forced product must be on the cluster. Listed products are never
// checked against the cluster, forced or not, so forcing only ever widens what
// is accepted. Returns a warning per forced product.
func (s *Server) checkGPUProducts(ctx context.Context, v catalog.Variant, products []string, force bool) ([]string, error) {
	listed := v.Requires.GPUProduct
	if len(listed) == 0 {
		return nil, nil
	}
	var off []string
	for _, p := range products {
		if !slices.Contains(listed, p) && !slices.Contains(off, p) {
			off = append(off, p)
		}
	}
	if len(off) == 0 {
		return nil, nil
	}
	if !force {
		return nil, fmt.Errorf("variant %s supports GPU products %s, not %s -- set forceGpuProducts to deploy on a product on this cluster that the catalog does not list",
			v.ID, strings.Join(listed, ", "), strings.Join(off, ", "))
	}
	nodes, err := s.nodes(ctx)
	if err != nil {
		return nil, &gpuInventoryError{err}
	}
	have := clusterProducts(nodes)
	var missing []string
	for _, p := range off {
		if !have[p] {
			missing = append(missing, p)
		}
	}
	if len(missing) > 0 {
		present := "none"
		if len(have) > 0 {
			present = strings.Join(slices.Sorted(maps.Keys(have)), ", ")
		}
		return nil, fmt.Errorf("forceGpuProducts: %s not on this cluster (have: %s)",
			strings.Join(missing, ", "), present)
	}
	warnings := make([]string, 0, len(off))
	for _, p := range off {
		warnings = append(warnings, fmt.Sprintf(
			"GPU product %s is not supported by variant %s in the catalog (supports %s); forced, so the variant's GPU count, image and values are used as published, untested on %s",
			p, v.ID, strings.Join(listed, ", "), p))
	}
	return warnings, nil
}

// recordedHF reads the HF repo of a plan written before plans recorded it, from
// the catalog the plan names or sits at -- never the default, which may be
// another catalog with the same model name. Best effort, and bounded so a dead
// catalog costs a refusal rather than the request's whole timeout.
func (s *Server) recordedHF(ctx context.Context, prev *plan.Plan) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	name := prev.Source.CatalogName
	if name == "" {
		repo, ok := s.CatalogFrom(ctx, prev.Source.Catalog)
		if !ok {
			return "", fmt.Errorf("the site lists no catalog at %s", prev.Source.Catalog)
		}
		name = repo.Name
	}
	cat, _, err := s.Catalog(ctx, name)
	if err != nil {
		return "", err
	}
	m, ok := cat.Model(prev.Source.Model)
	if !ok || m.Source.HF == "" {
		return "", fmt.Errorf("catalog %q has no %s", name, prev.Source.Model)
	}
	return m.Source.HF, nil
}

// serviceIDOf is the identity a release is deployed under. Read from the
// composed values rather than the form layer alone: a plan whose form never set
// one still runs under whatever the catalog or the chart named it, and that is
// the name an upgrade has to keep. Falls back to the release name, which is
// what a chart with no serviceId of its own uses.
func serviceIDOf(p *plan.Plan) string {
	if v, ok := values.Get(p.Values(), "serviceId"); ok {
		if s, ok := v.(string); ok && s != "" {
			return s
		}
	}
	return p.Release.Name
}

// currentPlan is the plan a release was last deployed from, read from the
// cluster and nowhere else.
//
// The plan ConfigMap is the source of truth. etcd is replicated and backed up;
// a sqlite file on one ReadWriteOnce volume is neither, so a database row
// claiming to know what is running is a second answer that can disagree with
// the cluster -- and it would disagree exactly when an apply fails between the
// two writes. The database is the audit log, and losing it costs the log.
func (s *Server) currentPlan(ctx context.Context, namespace, release string) (*plan.Plan, error) {
	b, err := s.readBackend(ctx, namespace, release)
	if err != nil {
		return nil, err
	}
	return b.Current(ctx, namespace, release)
}

// planOf decodes the plan beside a release record already in hand. Split out so
// a caller holding the record does not look the release up again to get it.
func planOf(rel *cluster.Release) (*plan.Plan, error) {
	if rel == nil {
		return nil, fmt.Errorf("no such release")
	}
	if len(rel.SwissFiles) == 0 {
		return nil, fmt.Errorf("release %q has no plan beside it -- swiss did not deploy it", rel.Name)
	}
	return plan.FromFiles(rel.SwissFiles)
}

// releaseRecord is the live release and whatever swiss recorded beside it, or
// nil when there is no such release. Absent is not an error: callers ask about
// releases that legitimately do not exist yet.
//
// An empty namespace means the site's, the same default compose applies. It
// used to mean "search every namespace in scope for this name", which made every
// status poll on the detail page a full cluster read -- twice over, once the
// plan was fetched too -- and would have answered with whichever namespace
// happened to sort first if two held the same release name.
func (s *Server) releaseRecord(ctx context.Context, namespace, release string) (*cluster.Release, error) {
	namespace, err := s.resolveNamespace(ctx, namespace, release)
	if err != nil {
		return nil, err
	}
	return s.probe.Release(ctx, namespace, release)
}

func (s *Server) handleReleasePlan(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := contextWithTimeout(r, 15*time.Second)
	defer cancel()
	p, err := s.currentPlan(ctx, r.PathValue("namespace"), r.PathValue("release"))
	if err != nil {
		writeError(w, http.StatusNotFound, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, p)
}

func (s *Server) handleDiff(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := contextWithTimeout(r, 5*time.Minute)
	defer cancel()

	p, flags, err := s.planFromRequest(ctx, r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	lock, err := s.previewLock(ctx, p.Release.Namespace, p.Release.Name)
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}

	// Not audited: a diff changes nothing, and one row per preview buried the
	// applies. What it would have recorded is in the apply's own output, which
	// is helmfile's diff.
	// Only skipSchemaValidation changes what a diff computes.
	res, err := s.runner().Diff(ctx, p, exec.ApplyOptions{SkipSchemaValidation: flags.SkipSchemaValidation})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"planHash": p.Hash,
		"changed":  res.Changed,
		"output":   res.Output,
		// Carry these back so apply can assert nothing moved in between.
		"revision": lock.Revision,
		"exists":   lock.Exists,
	})
}

// previewLock is the concurrency token a diff hands back as revision.
// Helm: the live helm revision.
// LLMService: metadata.generation (status.helm.revision is not the lock).
type previewLock struct {
	Revision int
	Exists   bool
}

func (s *Server) previewLock(ctx context.Context, namespace, name string) (previewLock, error) {
	ns, err := s.resolveNamespace(ctx, namespace, name)
	if err != nil {
		return previewLock{}, err
	}
	b, _, err := s.backendFor(ctx, ns, name)
	if err != nil {
		return previewLock{}, err
	}
	if b != nil && b.Name() == backendLLMSVC {
		u, err := s.llms.Get(ctx, ns, name)
		if apierrors.IsNotFound(err) {
			return previewLock{}, nil
		}
		if err != nil {
			return previewLock{}, err
		}
		return previewLock{Revision: int(u.GetGeneration()), Exists: true}, nil
	}
	st, err := exec.Lookup(ctx, s.probe, ns, name)
	if err != nil {
		return previewLock{}, err
	}
	return previewLock{Revision: st.Revision, Exists: st.Exists}, nil
}

func (s *Server) handleApply(mode exec.Mode) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := contextWithTimeout(r, 15*time.Minute)
		defer cancel()

		var req applyRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		switch req.ApplyWith {
		case "", backendHelm, backendLLMSVC:
		default:
			writeError(w, http.StatusBadRequest, fmt.Sprintf("applyWith %q is not helm or llmsvc", req.ApplyWith))
			return
		}
		if s.store == nil {
			writeError(w, http.StatusServiceUnavailable, "no database: apply needs a stored plan")
			return
		}
		p, err := s.store.Plan(ctx, req.PlanHash)
		if err != nil {
			writeError(w, http.StatusNotFound, err.Error())
			return
		}
		s.applyPlan(ctx, w, p, mode, req.ApplyWith, req.opts(mode))
	}
}

// apply takes the per-release lock and calls applyLocked. scaleTo holds that
// lock already and calls applyLocked directly. A busy lock is 409; nobody waits.
func (s *Server) apply(ctx context.Context, p *plan.Plan, mode exec.Mode, applyWith string, o applyOpts) (applyResult, error) {
	if p == nil || p.Release.Name == "" {
		return applyResult{}, fail(http.StatusBadRequest, "no plan")
	}
	if !s.tryApplyLock(p.Release.Namespace, p.Release.Name) {
		return applyResult{}, &applyBusyError{ns: p.Release.Namespace, release: p.Release.Name}
	}
	defer s.unlockApply(p.Release.Namespace, p.Release.Name)
	return s.applyLocked(ctx, p, mode, applyWith, o)
}

// applyLocked is where install, upgrade, rollback and the autoscaler refuse an
// uninstalling release. It runs under the release's lock, as the uninstall
// marker is written, so an apply cannot write its applying phase over the
// marker and an uninstall cannot start in the middle of an apply.
func (s *Server) applyLocked(ctx context.Context, p *plan.Plan, mode exec.Mode, applyWith string, o applyOpts) (applyResult, error) {
	if err := s.refuseUninstalling(ctx, p.Release.Namespace, p.Release.Name); err != nil {
		return applyResult{}, err
	}
	b, err := s.backendForApply(ctx, p, mode, applyWith)
	if err != nil {
		return applyResult{}, err
	}
	return b.Apply(ctx, p, mode, o)
}

// applyPlan is apply plus the HTTP response. Handlers stay here; the
// autoscaler calls apply and records the error itself.
func (s *Server) applyPlan(ctx context.Context, w http.ResponseWriter, p *plan.Plan, mode exec.Mode, applyWith string, o applyOpts) {
	res, err := s.apply(ctx, p, mode, applyWith, o)
	if err != nil {
		writeStatus(w, err, http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"planHash":    p.Hash,
		"release":     p.Release.Name,
		"revision":    res.Revision,
		"output":      res.Output,
		"status":      res.Status,
		"statusError": res.StatusError,
	})
}

// handleUninstall removes a release. A helm plan is marked uninstalling
// before helm runs and stays until that release's pods are gone. An LLMService
// delete returns once the API accepts it; the operator finishes the teardown.
func (s *Server) handleUninstall(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := contextWithTimeout(r, 15*time.Minute)
	defer cancel()

	ns, release := r.PathValue("namespace"), r.PathValue("release")
	if !s.tryApplyLock(ns, release) {
		// The lock may be held by the uninstall itself, still running helm,
		// or by another call while an LLMService is already being deleted.
		// Asking again is not a conflict: it is the same answer as a repeat
		// DELETE that does get the lock.
		if s.uninstallInflight(ns, release) || s.llmUninstalling(ns, release) || s.planPhase(ctx, ns, release) == phaseUninstalling {
			writeJSON(w, http.StatusOK, map[string]any{
				"release":   release,
				"namespace": ns,
				"output":    uninstallInProgress,
				"planError": "",
			})
			return
		}
		writeStatus(w, &applyBusyError{ns: ns, release: release}, http.StatusConflict)
		return
	}
	defer s.unlockApply(ns, release)
	b, _, err := s.backendFor(ctx, ns, release)
	if err != nil {
		writeStatus(w, err, http.StatusBadGateway)
		return
	}
	if b == nil {
		b = s.helmBackend()
	}
	res, err := b.Uninstall(ctx, ns, release)
	if err != nil {
		writeStatus(w, err, http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"release":   release,
		"namespace": ns,
		"output":    res.Output,
		"planError": res.PlanError,
	})
}

const (
	phaseApplying     = "applying"
	phaseApplied      = "applied"
	phaseFailed       = "failed"
	phaseUninstalling = "uninstalling"
)

// applyBudget bounds the cluster-changing half of an apply, which runs detached
// from the request. It is a deadlock guard, not a rollout timeout: helmDefaults
// set wait: false, so helmfile returns once the upgrade is accepted rather than
// once 40 minutes of weights have loaded.
const applyBudget = 15 * time.Minute

// detach is the context the cluster-changing half of an apply runs under: the
// caller's values, none of the caller's cancellation, and a deadline of its own.
//
// helmfile runs under exec.CommandContext, so while this was the request's
// context a browser navigating away SIGKILLed helm mid-upgrade -- leaving the
// release in pending-upgrade, which Check then refuses until someone runs
// `helm rollback` by hand. A client disconnect must not be able to wedge a
// release. The bookkeeping after the apply is detached for the same reason: a
// cancelled context there drops the audit row and strands status.yaml on
// "applying", describing an apply that in fact finished.
func detach(parent context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(parent), applyBudget)
}

type planStatus struct {
	Phase     string `yaml:"phase" json:"phase"`
	Action    string `yaml:"action,omitempty" json:"action,omitempty"`
	Revision  int    `yaml:"revision,omitempty" json:"revision,omitempty"`
	StartedAt string `yaml:"startedAt,omitempty" json:"startedAt,omitempty"`
	UpdatedAt string `yaml:"updatedAt,omitempty" json:"updatedAt,omitempty"`
	Error     string `yaml:"error,omitempty" json:"error,omitempty"`
	// Note is why this was done. Written here as well as to the audit log
	// because etcd is the half that is backed up: the reason a release was
	// rolled back outlives the sqlite file it was also recorded in.
	Note string `yaml:"note,omitempty" json:"note,omitempty"`
	// Forced records that this apply took fields another manager owned. It
	// belongs beside the release rather than only in the plan, because the plan
	// deliberately does not carry it: this says the hand edits that were on
	// this release are gone, and which apply removed them.
	Forced bool `yaml:"forced,omitempty" json:"forced,omitempty"`
}

func stamp(t time.Time) string { return t.UTC().Format(time.RFC3339) }

// planRef is the live workspace beside a release -- a ConfigMap, because that
// one is mounted. History is a Secret per revision, named and labelled the way
// helm names and labels its own: an archive is read, never mounted.
func planRef(namespace, release string) string {
	return namespace + "/" + cluster.PlanConfigMapPrefix + release
}

func archiveRef(namespace, release string, revision int) string {
	return fmt.Sprintf("%s/%s%s.v%d", namespace, cluster.PlanSecretPrefix, release, revision)
}

func archiveLabels(release string, revision int) map[string]string {
	return map[string]string{
		"owner":                        "swiss",
		"name":                         release,
		"version":                      strconv.Itoa(revision),
		"app.kubernetes.io/managed-by": "swiss",
	}
}

func archiveSelector(release string) string { return "owner=swiss,name=" + release }

// archivePlan copies the live workspace to the revision it produced, then drops
// whatever has fallen out of retention.
func (s *Server) archivePlan(ctx context.Context, namespace, release string, revision int) error {
	if s.writer == nil || revision <= 0 {
		return nil
	}
	data, err := s.probe.ConfigMap(ctx, planRef(namespace, release))
	if err != nil {
		return err
	}
	if len(data) == 0 {
		// Nothing beside the release: it was not deployed by swiss, so there is
		// no workspace to keep.
		return nil
	}
	if err := s.writer.PutSecret(ctx, archiveRef(namespace, release, revision), data, archiveLabels(release, revision)); err != nil {
		return err
	}
	return s.pruneArchives(ctx, namespace, release, revision)
}

// pruneArchives keeps the newest planHistory revisions. It lists rather than
// deleting revision-N, because revisions are not always contiguous: a failed
// apply still advances helm's counter.
func (s *Server) pruneArchives(ctx context.Context, namespace, release string, newest int) error {
	keep := s.cfg.Server.PlanHistory
	revs, err := s.archivedRevisions(ctx, namespace, release)
	if err != nil || len(revs) <= keep {
		return err
	}
	for _, r := range revs[keep:] {
		if err := s.writer.DeleteSecret(ctx, archiveRef(namespace, release, r)); err != nil {
			return err
		}
	}
	return nil
}

// deleteArchives removes every archived plan for the release. Best effort, the
// same as the uninstall that first deletes them: a list error is left for the
// next attempt, and a delete error is logged. DeleteSecret succeeds when the
// Secret is already gone. The plan ConfigMap is a different object and stays
// until the pods are gone.
func (s *Server) deleteArchives(ctx context.Context, ns, release string) {
	if s.writer == nil {
		return
	}
	revs, err := s.archivedRevisions(ctx, ns, release)
	if err != nil {
		return
	}
	for _, r := range revs {
		if err := s.writer.DeleteSecret(ctx, archiveRef(ns, release, r)); err != nil {
			s.log.WarnContext(ctx, "archived plan not removed", "release", release, "revision", r, "err", err)
		}
	}
}

// archivedRevisions is every revision with a plan beside it, newest first.
func (s *Server) archivedRevisions(ctx context.Context, namespace, release string) ([]int, error) {
	names, err := s.probe.SecretNames(ctx, namespace, archiveSelector(release))
	if err != nil {
		return nil, err
	}
	prefix := cluster.PlanSecretPrefix + release + ".v"
	var out []int
	for _, name := range names {
		n, err := strconv.Atoi(strings.TrimPrefix(name, prefix))
		if err != nil {
			continue
		}
		out = append(out, n)
	}
	sort.Sort(sort.Reverse(sort.IntSlice(out)))
	return out, nil
}

func (s *Server) writePlan(ctx context.Context, p *plan.Plan, st planStatus) error {
	if s.writer == nil {
		return fmt.Errorf("no cluster writer")
	}
	// The ConfigMap is the workspace: mounted, its keys are exactly the files
	// helmfile is run against. status.yaml is the one addition -- how the last
	// apply ended, which no file helmfile reads would carry.
	files, err := p.Files("")
	if err != nil {
		return err
	}
	status, err := yaml.Marshal(st)
	if err != nil {
		return err
	}
	files["status.yaml"] = string(status)
	return s.writer.PutConfigMap(ctx, planRef(p.Release.Namespace, p.Release.Name), files, phaseLabel(st.Phase), p.AdditionalAnnotations)
}

// inputAnnotationsFromFiles reads additionalAnnotations off plan.yaml so a
// rewrite that only changes status keeps them.
func inputAnnotationsFromFiles(files map[string]string) map[string]string {
	raw := files[plan.MetaFile]
	if raw == "" {
		return nil
	}
	p, err := plan.ParseYAML([]byte(raw))
	if err != nil {
		return nil
	}
	return p.AdditionalAnnotations
}

// phaseLabel is the metadata marker for a phase the deployments list has to
// see without reading status.yaml. Any other phase clears it: PutConfigMap
// replaces labels.
func phaseLabel(phase string) map[string]string {
	if phase == phaseUninstalling {
		return map[string]string{cluster.LabelPhase: phaseUninstalling}
	}
	return nil
}

func (s *Server) planFromRequest(ctx context.Context, r *http.Request) (*plan.Plan, applyFlags, error) {
	var body struct {
		planRequest
		PlanHash   string     `json:"planHash,omitempty"`
		ApplyFlags applyFlags `json:"applyFlags,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		return nil, applyFlags{}, err
	}
	if body.PlanHash != "" {
		if s.store == nil {
			return nil, body.ApplyFlags, fmt.Errorf("no database: pass a model instead of a planHash")
		}
		p, err := s.store.Plan(ctx, body.PlanHash)
		return p, body.ApplyFlags, err
	}
	p, err := s.compose(ctx, body.planRequest)
	return p, body.ApplyFlags, err
}

func (s *Server) runner() exec.Runner {
	return exec.Runner{HelmBin: s.cfg.Server.HelmBin, HelmfileBin: s.cfg.Server.HelmfileBin}
}

func (s *Server) record(ctx context.Context, action string, p *plan.Plan, res exec.Result, err error, started time.Time, note string, revision int) {
	s.recordRelease(ctx, action, p.Release.Namespace, p.Release.Name, p.Hash, res, err, started, note, revision)
}

// recordRelease is the audit write for operations that name a release rather
// than a plan. Uninstall is the only one: it needs no plan to run, so it cannot
// always supply a hash, and an empty one is honest rather than missing.
func (s *Server) recordRelease(ctx context.Context, action, namespace, release, planHash string, res exec.Result, err error, started time.Time, note string, revision int) {
	if s.store == nil {
		return
	}
	run := store.Run{
		Namespace: namespace, Release: release,
		Action: action, PlanHash: planHash, Changed: res.Changed, Output: res.Output,
		Note: note, Revision: revision,
		StartedAt: started.UTC().Format(time.RFC3339), EndedAt: time.Now().UTC().Format(time.RFC3339),
	}
	if err != nil {
		run.Error = err.Error()
	}
	if _, e := s.store.RecordRun(ctx, run); e != nil {
		s.log.ErrorContext(ctx, "run not recorded", "err", e)
	}
}

func actionName(m exec.Mode) string {
	if m == exec.Install {
		return "install"
	}
	return "apply"
}

// handleRuns serves the operation log: what was attempted, and how it ended.
//
// A swissd with no database serves an empty log rather than an error. Losing
// the volume costs the history and nothing else -- the deployments view still
// answers what is running, because that is read from the cluster.
func (s *Server) handleRuns(w http.ResponseWriter, r *http.Request) {
	if s.store == nil {
		writeJSON(w, http.StatusOK, map[string]any{"runs": []any{}, "hasStore": false})
		return
	}
	ctx, cancel := contextWithTimeout(r, 15*time.Second)
	defer cancel()

	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	runs, err := s.store.RunsFiltered(ctx, store.RunFilter{
		Namespace: q.Get("namespace"),
		Release:   q.Get("release"),
		Action:    q.Get("action"),
		Limit:     limit,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if runs == nil {
		runs = []store.Run{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"runs": runs, "hasStore": true})
}

// handleRun is one row with its output -- the helmfile stderr behind a failed
// apply, which lives nowhere else once the process is gone.
func (s *Server) handleRun(w http.ResponseWriter, r *http.Request) {
	if s.store == nil {
		writeError(w, http.StatusServiceUnavailable, "no database: this swissd keeps no operation log")
		return
	}
	ctx, cancel := contextWithTimeout(r, 15*time.Second)
	defer cancel()

	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "run id must be a number")
		return
	}
	run, err := s.store.Run(ctx, id)
	if err != nil {
		writeError(w, http.StatusNotFound, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, run)
}

func mustYAML(t values.Tree) string {
	b, err := yaml.Marshal(t)
	if err != nil {
		return ""
	}
	return string(b)
}
