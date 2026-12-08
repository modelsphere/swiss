// Package site holds the cluster-shaped half of a deploy: the values a public
// catalog cannot know and a deploy form should not have to retype.
//
// A profile lives in the private charts repo next to deploys/, because that is
// already where namespace, route and serviceId truth lives.
package site

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/modelsphere/swiss/internal/catalog"
	"github.com/modelsphere/swiss/internal/gpu"
	"github.com/modelsphere/swiss/internal/modelkey"
	"github.com/modelsphere/swiss/internal/values"
	"gopkg.in/yaml.v3"
)

type Profile struct {
	Name string `yaml:"name" json:"name"`

	// Namespace a release lands in unless the deploy overrides it.
	Namespace string `yaml:"namespace,omitempty" json:"namespace,omitempty"`

	// ApplyWith is the backend an install naming none uses: "helm" or
	// "llmsvc". Empty means helm. A release already in the cluster stays on the
	// backend that owns it. llmsvc needs the LLMService CRD; when that CRD is
	// not served, discovery fails, or swissd has no llmservices grant, new
	// installs stay on helm and /api/cluster says so.
	ApplyWith string `yaml:"applyWith,omitempty" json:"applyWith,omitempty"`

	// Catalogs are the catalog repos this site deploys from, each under a name
	// the pages and plan requests use. Viewing the catalog or deploying picks
	// one; with a single repo there is nothing to pick, and with several the one
	// marked default is picked unless another is named.
	//
	// Set here they win over swissd's config file. Which catalogs a cluster
	// reads is a property of the cluster, like the chart repo and the image
	// mirror below, and this is the document an operator can edit without a
	// helm upgrade. The config file names one catalog, which stays the
	// install-time default and what `swiss` on a laptop uses: the CLI cannot
	// read this ConfigMap.
	Catalogs []CatalogRepo `yaml:"catalogs,omitempty" json:"catalogs,omitempty"`

	// Catalog is the single-catalog spelling from before there could be
	// several, read as one repo named "default". Setting both it and Catalogs
	// is refused rather than merged: which one wins would be a guess.
	Catalog string `yaml:"catalog,omitempty" json:"catalog,omitempty"`

	// ChartRepo is where charts are pulled from -- the registry the catalog
	// deliberately does not name. Empty means a local chart path, which is fine
	// for the CLI and not for a server.
	ChartRepo string `yaml:"chartRepo,omitempty" json:"chartRepo,omitempty"`
	ChartPath string `yaml:"chartPath,omitempty" json:"chartPath,omitempty"`

	// Registry rewrites engine image repositories to a mirror. The catalog pins
	// which build (image.tag); this says where it is pulled from.
	//
	// omitempty on the yaml tags of these sections, and not on the json ones:
	// the form editor round-trips a profile through Marshal, and a section
	// nobody filled in should come back absent rather than as `cache: {}`. The
	// JSON the web reads keeps them, so a form field has something to bind to.
	Registry Registry `yaml:"registry,omitempty" json:"registry"`

	Model    ModelPaths `yaml:"model" json:"model"`
	Schedule Schedule   `yaml:"schedule,omitempty" json:"schedule"`
	Cache    Cache      `yaml:"cache,omitempty" json:"cache"`
	Scaler   Scaler     `yaml:"scaler,omitempty" json:"scaler"`
	PDScale  PDScale    `yaml:"pdScale,omitempty" json:"pdScale"`
	Route    Route      `yaml:"route,omitempty" json:"route"`
	Nodes    Nodes      `yaml:"nodes,omitempty" json:"nodes"`

	// Defaults are the site's preferences, composed beneath the catalog so a
	// variant overrides them. Every other section is a fact about this cluster
	// and composes above the catalog.
	Defaults Defaults `yaml:"defaults,omitempty" json:"defaults"`

	// Inputs are answers the web uses for catalog inputs. swiss serves the list
	// on the profile API and does not apply it when composing. Strings may use
	// pathTemplate's placeholders; the web fills them.
	Inputs []Input `yaml:"inputs,omitempty" json:"inputs,omitempty"`

	// Presets are named values a deploy may pick one of. The console merges the
	// picked one into the form layer; swissd composes nothing from them.
	Presets map[string]Preset `yaml:"presets,omitempty" json:"presets,omitempty"`

	// Sites are the other clusters' swissd instances, for the nav switcher.
	//
	// In the profile rather than swissd's config because it is a fact about the
	// estate, and the profile is the half an operator can edit from the web --
	// a new cluster should not need a helm upgrade of every other one to become
	// reachable from them.
	//
	// Config, not discovery: there is no registry of swissd instances, and each
	// one serves this same switcher, so any of them is a valid entry point.
	Sites []Site `yaml:"sites,omitempty" json:"sites,omitempty"`

	Extra values.Tree `yaml:"extra,omitempty" json:"extra,omitempty"`
}

// Input is one site answer, keyed by a catalog input's key. A list entry rather
// than a map key, so a key such as volumes.[name=x].path is a plain string.
type Input struct {
	Key   string `yaml:"key" json:"key"`
	Value any    `yaml:"value" json:"value"`
}

type Preset struct {
	Description string      `yaml:"description,omitempty" json:"description,omitempty"`
	Values      values.Tree `yaml:"values,omitempty" json:"values,omitempty"`
}

// Site is one other swissd, by name and address. The URL is where a browser
// goes, so it is an origin this one links to and never calls.
type Site struct {
	Name string `yaml:"name" json:"name"`
	URL  string `yaml:"url" json:"url"`
}

// Schedule is what this cluster puts a GPU workload on by default. Both are
// form-owned, so a deploy overrides either; absent means the chart's default.
type Schedule struct {
	PriorityClassName string `yaml:"priorityClassName,omitempty" json:"priorityClassName,omitempty"`
	SchedulerName     string `yaml:"schedulerName,omitempty" json:"schedulerName,omitempty"`
}

type Registry struct {
	// Mirror replaces the registry host/org of an image repository. "" disables
	// the rewrite and the catalog's repository is used as-is.
	Mirror string `yaml:"mirror,omitempty" json:"mirror,omitempty"`
}

type ModelPaths struct {
	Affinity    string   `yaml:"affinity,omitempty" json:"affinity,omitempty"`
	LabelPrefix string   `yaml:"labelPrefix,omitempty" json:"labelPrefix,omitempty"`
	RootDirs    []string `yaml:"rootDirs,omitempty" json:"rootDirs,omitempty"`
	// PathTemplate builds model.localPath from the catalog's source.hf.
	// {{hf}} is the full repo id, {{org}} and {{name}} its halves, {{model}} the
	// catalog entry name. A template rather than a per-model table: a site that
	// has to add a row here for every model in a public catalog will not keep up.
	PathTemplate string `yaml:"pathTemplate" json:"pathTemplate"`
	// Overrides, keyed by catalog model name, for weights that do not sit where
	// the template says. Real layouts are not uniform; a template with no escape
	// hatch just means the first irregular model cannot be deployed at all.
	Overrides map[string]string `yaml:"overrides,omitempty" json:"overrides,omitempty"`
}

// ModelRootDirs returns explicit model-store roots or the template's static parent.
func (m ModelPaths) ModelRootDirs() []string {
	if len(m.RootDirs) > 0 {
		return m.RootDirs
	}
	prefix, _, _ := strings.Cut(m.PathTemplate, "{{")
	if prefix == "" {
		return nil
	}
	root := filepath.Dir(prefix)
	if root == "." {
		return nil
	}
	return []string{root}
}

type Cache struct {
	Enabled  bool   `yaml:"enabled,omitempty" json:"enabled,omitempty"`
	HostPath string `yaml:"hostPath,omitempty" json:"hostPath,omitempty"`
}

type Scaler struct {
	// ServerAddress is what the chart receives: the decision server or the
	// Prometheus query API, depending on which provider a deploy selects.
	ServerAddress string `yaml:"serverAddress,omitempty" json:"serverAddress,omitempty"`
	// SLOAddress is the SLO API swissd calls to read and edit LLMSLORequirement
	// thresholds. Same service as ServerAddress. It is not copied into chart
	// values. Empty means DefaultSLOAddress.
	SLOAddress string `yaml:"sloAddress,omitempty" json:"sloAddress,omitempty"`
	// SLOTokenSecret is "namespace/name" of the Secret holding the bearer
	// token, SLOTokenKey the key within it. A bare name is swissd's own
	// namespace. The profile is a ConfigMap, so the token is not written here.
	SLOTokenSecret string            `yaml:"sloTokenSecret,omitempty" json:"sloTokenSecret,omitempty"`
	SLOTokenKey    string            `yaml:"sloTokenKey,omitempty" json:"sloTokenKey,omitempty"`
	ServerHeaders  map[string]string `yaml:"serverHeaders,omitempty" json:"serverHeaders,omitempty"`
	// AutoscalePeriod is read only to move it into pdScale.syncPeriodSeconds:
	// profiles from before pdScale set it here.
	AutoscalePeriod string `yaml:"autoscalePeriod,omitempty" json:"-"`
}

// PDScale is swissd's PD slice autoscaler. The fields are named after the
// LLMScaler spec fields they mirror.
type PDScale struct {
	// SyncPeriodSeconds is how often swissd asks decision-gen for a slice
	// count. Unset is 60.
	SyncPeriodSeconds int `yaml:"syncPeriodSeconds,omitempty" json:"syncPeriodSeconds,omitempty"`
	// DeferTimeoutSeconds is how long a hold may defer a scale before it is
	// applied anyway. Unset is 600; 0 never times out.
	DeferTimeoutSeconds *int `yaml:"deferTimeoutSeconds,omitempty" json:"deferTimeoutSeconds,omitempty"`
}

const (
	DefaultSyncPeriodSeconds   = 60
	DefaultDeferTimeoutSeconds = 600
)

func (ps PDScale) SyncPeriod() time.Duration {
	if ps.SyncPeriodSeconds > 0 {
		return time.Duration(ps.SyncPeriodSeconds) * time.Second
	}
	return DefaultSyncPeriodSeconds * time.Second
}

// DeferTimeout is 0 when the scale is deferred indefinitely.
func (ps PDScale) DeferTimeout() time.Duration {
	if ps.DeferTimeoutSeconds != nil {
		return time.Duration(*ps.DeferTimeoutSeconds) * time.Second
	}
	return DefaultDeferTimeoutSeconds * time.Second
}

type Defaults struct {
	Features FeatureDefaults `yaml:"features,omitempty" json:"features"`
}

// FeatureDefaults are per-site <section>.enabled defaults. Unset is on.
// modelRoute is not one: it is route.enabled, a site fact the variant cannot
// override.
type FeatureDefaults struct {
	Cart           *bool `yaml:"cart,omitempty" json:"cart,omitempty"`
	ServiceMonitor *bool `yaml:"serviceMonitor,omitempty" json:"serviceMonitor,omitempty"`
	SLORequirement *bool `yaml:"sloRequirement,omitempty" json:"sloRequirement,omitempty"`
	Scaler         *bool `yaml:"scaler,omitempty" json:"scaler,omitempty"`
}

// Resolve gives each feature's default by chart section.
func (f FeatureDefaults) Resolve() map[string]bool {
	on := func(b *bool) bool { return b == nil || *b }
	return map[string]bool{
		"cart":           on(f.Cart),
		"serviceMonitor": on(f.ServiceMonitor),
		"sloRequirement": on(f.SLORequirement),
		"scaler":         on(f.Scaler),
	}
}

// DefaultSLOAddress is the in-cluster SLO API when the profile names none.
const DefaultSLOAddress = "http://slo-api.llm-scaler.svc:80"

// DefaultDecisionAddress is the in-cluster decision server when the profile
// names none.
const DefaultDecisionAddress = "http://decision-gen.llm-scaler.svc:80"

// DecisionServer is the address swissd calls for PD slice decisions.
func (sc Scaler) DecisionServer() string {
	if a := strings.TrimRight(strings.TrimSpace(sc.ServerAddress), "/"); a != "" {
		return a
	}
	return DefaultDecisionAddress
}

// SLOServer is the address swissd calls, defaulted.
func (sc Scaler) SLOServer() string {
	if a := strings.TrimRight(strings.TrimSpace(sc.SLOAddress), "/"); a != "" {
		return a
	}
	return DefaultSLOAddress
}

// SLOTokenRef qualifies a bare secret name with swissd's namespace.
func (sc Scaler) SLOTokenRef(ns string) string {
	if sc.SLOTokenSecret == "" || ns == "" || strings.Contains(sc.SLOTokenSecret, "/") {
		return sc.SLOTokenSecret
	}
	return ns + "/" + sc.SLOTokenSecret
}

// SLOTokenKeyName is the data key the token is read from.
func (sc Scaler) SLOTokenKeyName() string {
	if sc.SLOTokenKey != "" {
		return sc.SLOTokenKey
	}
	return "token"
}

type Route struct {
	// Enabled is modelRoute.enabled for every deploy here, above the catalog
	// so no variant can publish a route on its own. A deploy can still turn
	// routing on or off. Unset is off.
	Enabled bool `yaml:"enabled,omitempty" json:"enabled,omitempty"`
	// NginxConfigMap is the shared openresty ConfigMap ("ns/name") every model
	// on one entrypoint writes a key into. The route-collision preflight is
	// scoped to this value.
	NginxConfigMap   string `yaml:"nginxConfigMap,omitempty" json:"nginxConfigMap,omitempty"`
	NginxService     string `yaml:"nginxService,omitempty" json:"nginxService,omitempty"`
	NginxSelector    string `yaml:"nginxSelector,omitempty" json:"nginxSelector,omitempty"`
	MonitorConfigMap string `yaml:"monitorConfigMap,omitempty" json:"monitorConfigMap,omitempty"`
	// Gateway is the public base URL openresty is served on from outside the
	// cluster, e.g. https://llm.example.com. Display only: a model's URL is
	// <gateway>/<route>. Every check still calls nginxService in-cluster, so a
	// wrong or absent gateway changes nothing but what the status page shows.
	Gateway string `yaml:"gateway,omitempty" json:"gateway,omitempty"`
	// NginxPort is the entrypoint's port; the readiness check calls
	// http://<nginxService>:<port>/<route>/v1/models. Defaults to 8080.
	NginxPort int `yaml:"nginxPort,omitempty" json:"nginxPort,omitempty"`
	// Auth is how swissd authenticates when it calls the entrypoint. Only the
	// serving and health checks do; nothing else here talks to a model.
	Auth RouteAuth `yaml:"auth,omitempty" json:"auth"`
}

// ModelURL is where a route is reached from outside, empty when the profile
// names no gateway.
func (r Route) ModelURL(route string) string {
	if r.Gateway == "" || route == "" {
		return ""
	}
	return strings.TrimSuffix(r.Gateway, "/") + "/" + strings.TrimPrefix(route, "/")
}

// RouteAuth names a credential rather than holding one. The site profile is a
// ConfigMap, so a bearer token written here would be readable by anyone who can
// read the profile -- the Secret indirection is the whole point of the type.
type RouteAuth struct {
	// Header the key is sent in and the prefix before it. The defaults are the
	// OpenAI convention: `Authorization: Bearer <key>`.
	Header string `yaml:"header,omitempty" json:"header,omitempty"`
	Prefix string `yaml:"prefix,omitempty" json:"prefix,omitempty"`
	// SecretRef is "namespace/name" of the Secret holding the key, SecretKey
	// the key within it. A bare name is swissd's own namespace. The namespace
	// must be one swissd was granted, or the read fails the way any other
	// unlisted namespace does.
	SecretRef string `yaml:"secretRef,omitempty" json:"secretRef,omitempty"`
	SecretKey string `yaml:"secretKey,omitempty" json:"secretKey,omitempty"`
	// Headers are sent on every call to the entrypoint. Not a place for
	// credentials, for the same reason as above.
	Headers map[string]string `yaml:"headers,omitempty" json:"headers,omitempty"`
}

// HeaderName is where the key goes, defaulted.
func (a RouteAuth) HeaderName() string {
	if a.Header != "" {
		return a.Header
	}
	return "Authorization"
}

// SecretReference is SecretRef as "namespace/name", qualifying a bare name with
// ns -- swissd's own namespace, where a key written for swissd to send is
// created. Where the entrypoint runs is a separate fact and not a default.
func (a RouteAuth) SecretReference(ns string) string {
	if a.SecretRef == "" || ns == "" || strings.Contains(a.SecretRef, "/") {
		return a.SecretRef
	}
	return ns + "/" + a.SecretRef
}

// KeyPrefix is what precedes the key. An explicitly empty prefix on a custom
// header is meaningful -- `X-Api-Key: <key>` carries no scheme -- so it is only
// defaulted when the header is too.
func (a RouteAuth) KeyPrefix() string {
	if a.Prefix != "" {
		return a.Prefix
	}
	if a.Header == "" {
		return "Bearer "
	}
	return ""
}

type Nodes struct {
	// GPUsPerNode is what a full GPU node has, used to derive
	// cache.maxSlotsPerNode. 0 leaves that value to the chart's default.
	GPUsPerNode int `yaml:"gpusPerNode,omitempty" json:"gpusPerNode,omitempty"`
	// GPUs is every GPU resource this cluster's nodes advertise, the label
	// telling its products apart, and where products are named otherwise:
	// the only GPU table there is. Required; empty is a site without GPUs.
	// A pointer, so a missing or null value is told from [].
	GPUs *gpu.Table `yaml:"gpus,omitempty" json:"gpus,omitempty"`
	// GPUProductAliases is ignored for placement. It is still read, served and
	// saved, so a site page from before gpus keeps working.
	//
	// Deprecated: name products in GPUs.
	GPUProductAliases map[string][]string `yaml:"gpuProductAliases,omitempty" json:"gpuProductAliases,omitempty"`
}

// GPUTable is the GPU table this site places deploys with.
func (n Nodes) GPUTable() gpu.Table {
	if n.GPUs == nil {
		return nil
	}
	return *n.GPUs
}

// Names are trimmed like catalog and site names, since the site page writes
// this list. A resource is listed once, and a label value names one product
// under it, or inventory could not say which a node carries.
func (n *Nodes) checkGPUs() error {
	if n.GPUs == nil {
		return fmt.Errorf("nodes.gpus is required: the GPU resources this cluster's nodes advertise, or [] for none. swissd adds the well-known ones to a profile it can write when it starts; otherwise add\n%s", gpusBlock())
	}
	listed := map[string]bool{}
	for i := range *n.GPUs {
		g := &(*n.GPUs)[i]
		where := fmt.Sprintf("nodes.gpus[%d]", i)
		g.Vendor, g.Resource, g.LabelKey = strings.TrimSpace(g.Vendor), strings.TrimSpace(g.Resource), strings.TrimSpace(g.LabelKey)
		switch {
		case g.Vendor == "" || g.Resource == "" || g.LabelKey == "":
			return fmt.Errorf("%s needs vendor, resource and labelKey", where)
		case listed[g.Resource]:
			return fmt.Errorf("%s: %s is listed twice", where, g.Resource)
		}
		listed[g.Resource] = true
		names := map[string]string{}
		products := map[string]bool{}
		for j := range g.Products {
			p := &g.Products[j]
			p.Product = strings.TrimSpace(p.Product)
			switch {
			case p.Product == "":
				return fmt.Errorf("%s.products[%d]: empty product name", where, j)
			case products[p.Product]:
				return fmt.Errorf("%s.products[%d]: %s is listed twice", where, j, p.Product)
			}
			products[p.Product] = true
			for k, v := range p.Values {
				p.Values[k] = strings.TrimSpace(v)
			}
			for _, v := range append([]string{p.Product}, p.Values...) {
				if v == "" {
					return fmt.Errorf("%s.products[%d]: %s has an empty value", where, j, p.Product)
				}
				if other, ok := names[v]; ok && other != p.Product {
					return fmt.Errorf("%s: %q names both %s and %s", where, v, other, p.Product)
				}
				names[v] = p.Product
			}
		}
	}
	return nil
}

// Load reads a profile file.
func Load(path string) (*Profile, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return Parse(raw, path)
}

// Parse decodes a profile from bytes. The CLI reads a file and the server reads
// a ConfigMap out of the cluster the profile describes; both land here, so the
// two cannot validate differently.
//
// This package deliberately does not know about Kubernetes. The server fetches
// the ConfigMap through its cluster probe and hands the bytes over, which keeps
// profile parsing testable without a cluster or a fake for one.
func Parse(raw []byte, origin string) (*Profile, error) {
	var p Profile
	dec := yaml.NewDecoder(strings.NewReader(string(raw)))
	dec.KnownFields(true)
	if err := dec.Decode(&p); err != nil {
		return nil, fmt.Errorf("%s: %w", origin, err)
	}
	if p.Name == "" {
		return nil, fmt.Errorf("%s: name is required", origin)
	}
	if p.Model.PathTemplate == "" {
		return nil, fmt.Errorf("%s: model.pathTemplate is required -- the catalog gives an identity, not a path", origin)
	}
	switch p.Model.Affinity {
	case "", "off", "required", "preferred":
	default:
		return nil, fmt.Errorf("%s: model.affinity %q is not off, required or preferred", origin, p.Model.Affinity)
	}
	if p.Model.LabelPrefix == "" {
		p.Model.LabelPrefix = modelkey.DefaultPrefix
	}
	if d, err := time.ParseDuration(strings.TrimSpace(p.Scaler.AutoscalePeriod)); err == nil && d >= time.Second && p.PDScale.SyncPeriodSeconds == 0 {
		p.PDScale.SyncPeriodSeconds = int(d / time.Second)
	}
	p.Scaler.AutoscalePeriod = ""
	if p.PDScale.SyncPeriodSeconds < 0 {
		return nil, fmt.Errorf("%s: pdScale.syncPeriodSeconds %d is negative", origin, p.PDScale.SyncPeriodSeconds)
	}
	if t := p.PDScale.DeferTimeoutSeconds; t != nil && *t < 0 {
		return nil, fmt.Errorf("%s: pdScale.deferTimeoutSeconds %d is negative", origin, *t)
	}
	p.ApplyWith = strings.TrimSpace(p.ApplyWith)
	switch p.ApplyWith {
	case "", "helm", "llmsvc":
	default:
		return nil, fmt.Errorf("%s: applyWith %q is not helm or llmsvc", origin, p.ApplyWith)
	}
	p.Catalog = strings.TrimSpace(p.Catalog)
	if p.Catalog != "" && len(p.Catalogs) > 0 {
		return nil, fmt.Errorf("%s: catalog and catalogs are both set -- move catalog into catalogs", origin)
	}
	if err := checkCatalogURL(p.Catalog); err != nil {
		return nil, fmt.Errorf("%s: catalog %w", origin, err)
	}
	// A name is what a page and a plan request select by, so it has to be
	// unique; one index listed twice is two names for one catalog, which a
	// deployment row could only report under one of them. One base url can
	// serve both schemas, though -- index.json and index-v2.json side by side,
	// v1 models staying in the first -- and those are two catalogs.
	names, keys := map[string]bool{}, map[string]string{}
	dflt := ""
	for i, c := range p.Catalogs {
		c.Name, c.URL = strings.TrimSpace(c.Name), strings.TrimSpace(c.URL)
		schema, err := catalog.NormalizeSchema(c.SchemaVersion)
		if err != nil {
			return nil, fmt.Errorf("%s: catalogs[%d]: %w", origin, i, err)
		}
		c.SchemaVersion = schema
		key := catalog.CacheKey(c.URL, schema)
		switch {
		case c.Name == "" || c.URL == "":
			return nil, fmt.Errorf("%s: catalogs[%d] needs both name and url", origin, i)
		case !validCatalogName(c.Name):
			return nil, fmt.Errorf("%s: catalogs[%d] name %q must be lowercase letters, digits, '.', '-' or '_', starting with a letter or digit", origin, i, c.Name)
		case names[c.Name]:
			return nil, fmt.Errorf("%s: catalogs[%d]: name %q is listed twice", origin, i, c.Name)
		case keys[key] != "":
			return nil, fmt.Errorf("%s: catalogs[%d]: %s is already listed as %q", origin, i, c.URL, keys[key])
		}
		if err := checkCatalogURL(c.URL); err != nil {
			return nil, fmt.Errorf("%s: catalogs[%d] url %w", origin, i, err)
		}
		if err := checkWritable(c); err != nil {
			return nil, fmt.Errorf("%s: catalogs[%d] %w", origin, i, err)
		}
		p.Catalogs[i] = c
		names[c.Name], keys[key] = true, c.Name
		// Two defaults is no default: which one a page opens in would be a guess.
		if c.Default {
			if dflt != "" {
				return nil, fmt.Errorf("%s: catalogs %q and %q are both marked default -- at most one is", origin, dflt, c.Name)
			}
			dflt = c.Name
		}
	}
	// A half-filled site is a dead entry in the switcher: a name that goes
	// nowhere, or an address with nothing to click. Refused here rather than
	// rendered, because the web writes this list now.
	for i, s := range p.Sites {
		s.Name = strings.TrimSpace(s.Name)
		s.URL = strings.TrimSpace(s.URL)
		p.Sites[i] = s
		if s.Name == "" || s.URL == "" {
			return nil, fmt.Errorf("%s: sites[%d] needs both name and url", origin, i)
		}
		if !strings.HasPrefix(s.URL, "http://") && !strings.HasPrefix(s.URL, "https://") {
			return nil, fmt.Errorf("%s: sites[%d] url %q must start with http:// or https://", origin, i, s.URL)
		}
	}
	// A list does not catch a key written twice the way a YAML map does.
	seen := map[string]bool{}
	for i, in := range p.Inputs {
		switch {
		case in.Key == "":
			return nil, fmt.Errorf("%s: inputs[%d]: key is required", origin, i)
		case seen[in.Key]:
			return nil, fmt.Errorf("%s: inputs[%d]: key %q is listed twice", origin, i, in.Key)
		}
		seen[in.Key] = true
	}
	if err := p.Nodes.checkGPUs(); err != nil {
		return nil, fmt.Errorf("%s: %w", origin, err)
	}
	return &p, nil
}

// CatalogRepo is one catalog a site deploys from.
type CatalogRepo struct {
	// Name is what the pages, a plan request and a deployment row call it.
	Name string `yaml:"name" json:"name"`
	// URL is an https base or an absolute path, the shape the config file takes.
	URL string `yaml:"url" json:"url"`
	// SchemaVersion selects which published index the URL resolves to: "v2"
	// reads index-v2.json, "v1" index.json. Unset reads index.json as before,
	// or a URL naming its .json file by that document's own apiVersion, so an
	// existing profile means what it always did.
	SchemaVersion string `yaml:"schemaVersion,omitempty" json:"schemaVersion,omitempty"`
	// Default is the catalog a page opens in, and a request uses, when none is
	// named. At most one is; with none, several catalogs have to be named.
	Default bool `yaml:"default,omitempty" json:"default,omitempty"`
	// Writable marks a catalog-server catalog the console edits through its
	// api/v2; swissd itself only reads it. The token is the console's, not
	// written here: the profile is a ConfigMap.
	Writable bool `yaml:"writable,omitempty" json:"writable,omitempty"`
}

// DefaultCatalogName is what a lone catalog is called: the profile's legacy
// catalog field, or the one in swissd's config file.
const DefaultCatalogName = "default"

// CatalogRepos is the list a site deploys from: Catalogs, or a lone Catalog
// read as one repo named "default". Empty when the profile names none.
func (p Profile) CatalogRepos() []CatalogRepo {
	if len(p.Catalogs) > 0 {
		return p.Catalogs
	}
	if p.Catalog != "" {
		return []CatalogRepo{{Name: DefaultCatalogName, URL: p.Catalog}}
	}
	return nil
}

// checkCatalogURL refuses a relative path. It has no meaning here: this
// document is read from a ConfigMap, so there is no file for it to be relative
// to, and resolving it against whatever swissd's working directory happens to
// be would be a guess.
func checkCatalogURL(c string) error {
	if c != "" && !strings.HasPrefix(c, "http://") && !strings.HasPrefix(c, "https://") && !strings.HasPrefix(c, "/") {
		return fmt.Errorf("%q must be an http:// or https:// url, or an absolute path", c)
	}
	return nil
}

// checkWritable guards for writable catalog: must be in schema v2 and HTTP(s) protocol
func checkWritable(c CatalogRepo) error {
	switch {
	case !c.Writable:
		return nil
	case c.SchemaVersion != "v2":
		return fmt.Errorf("writable needs schemaVersion v2: catalog-server serves v2 only")
	case !strings.HasPrefix(c.URL, "http://") && !strings.HasPrefix(c.URL, "https://"):
		return fmt.Errorf("writable needs an http:// or https:// url: writes go to the catalog's api/v2")
	}
	return nil
}

func validCatalogName(n string) bool {
	for i, r := range n {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
		case i > 0 && (r == '.' || r == '-' || r == '_'):
		default:
			return false
		}
	}
	return n != "" && len(n) <= 63
}

// LocalPath renders model.localPath for one model.
func (p Profile) LocalPath(hf, model string) (string, error) {
	if v, ok := p.Model.Overrides[model]; ok {
		return v, nil
	}
	if _, _, ok := strings.Cut(hf, "/"); !ok {
		return "", fmt.Errorf("source.hf %q is not org/name", hf)
	}
	out, err := fill(p.Model.PathTemplate, hf, model)
	if err != nil {
		return "", fmt.Errorf("model.pathTemplate %w", err)
	}
	return out, nil
}

// fill replaces {{hf}} (the repo id), {{org}} and {{name}} (its halves) and {{model}} (the entry name).
func fill(tmpl, hf, model string) (string, error) {
	if hf == "" {
		for _, ph := range []string{"{{hf}}", "{{org}}", "{{name}}"} {
			if strings.Contains(tmpl, ph) {
				return "", fmt.Errorf("%q uses %s, and the model has no source.hf", tmpl, ph)
			}
		}
	}
	org, name, _ := strings.Cut(hf, "/")
	out := strings.NewReplacer("{{hf}}", hf, "{{org}}", org, "{{name}}", name, "{{model}}", model).Replace(tmpl)
	if strings.Contains(out, "{{") {
		return "", fmt.Errorf("%q has an unknown placeholder", tmpl)
	}
	return out, nil
}

// MirrorImage rewrites an image repository to the site's mirror, keeping the
// final path element. Returns the input unchanged when no mirror is configured.
func (p Profile) MirrorImage(repository string) string {
	if p.Registry.Mirror == "" {
		return repository
	}
	parts := strings.Split(repository, "/")
	return strings.TrimSuffix(p.Registry.Mirror, "/") + "/" + parts[len(parts)-1]
}
