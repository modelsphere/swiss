package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/modelsphere/swiss/internal/catalog"
	"github.com/modelsphere/swiss/internal/cluster"
	"github.com/modelsphere/swiss/internal/llmsvc"
	"github.com/modelsphere/swiss/internal/plan"
	"github.com/modelsphere/swiss/internal/site"
	"github.com/modelsphere/swiss/internal/values"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

type releaseStatus struct {
	UID        string        `json:"uid,omitempty"`
	Release    string        `json:"release"`
	Namespace  string        `json:"namespace"`
	Exists     bool          `json:"exists"`
	Revision   int           `json:"revision"`
	HelmStatus string        `json:"helmStatus,omitempty"`
	Pods       []cluster.Pod `json:"pods"`
	Ready      int           `json:"ready"`
	Total      int           `json:"total"`
	Route      string        `json:"route,omitempty"`
	// URL is that route on the site's gateway, when the profile names one.
	URL string `json:"url,omitempty"`
	// Model is what the engine advertises, so a caller can name it in a request.
	Model string `json:"model,omitempty"`
	// AuthHeader and AuthPrefix are how the entrypoint expects a key, for the
	// benefit of a worked example. Names only -- the key itself stays in its
	// Secret. AuthPrefix is not omitted when empty: a custom header usually
	// carries the key with no scheme, and that is a real answer.
	AuthHeader string `json:"authHeader,omitempty"`
	AuthPrefix string `json:"authPrefix"`
	Warning    string `json:"warning,omitempty"`
	// Drift is set when the catalog republished the version and variant this
	// release runs, under a different entry digest. A warning: upgrade is
	// still accepted. Computed here, for one release, and not on the list.
	Drift string `json:"drift,omitempty"`
	// External is an LLMService swiss did not write.
	External bool `json:"external,omitempty"`
	// EditedInPlace is an llmsvc release whose plan-hash annotation does not
	// match the live spec.
	EditedInPlace bool `json:"editedInPlace,omitempty"`
	// Plan is the last apply, whichever backend ran it. On helm it is the status
	// key written beside the release on every apply, the only thing that can say
	// an apply was started and never finished -- helm's own status describes the
	// last apply that returned. On llmsvc it is read from the LLMService
	// (llmPlanStatus); Service carries the operator's own words.
	Plan *planStatus `json:"planStatus,omitempty"`
	// Backend is helm or llmsvc when swiss manages the release.
	Backend     string            `json:"backend,omitempty"`
	Annotations map[string]string `json:"annotations,omitempty"`
	// CanaryState, ManagedBy, and AssignedTo are unused and always omitted.
	//
	// Deprecated: swiss no longer interprets Canary metadata; use
	// annotations["swiss.modelsphere.dev/ext.*"] or the Canary plugin API.
	// Scheduled for removal in v2.
	CanaryState    string         `json:"canaryState,omitempty"`
	ManagedBy      any            `json:"managedBy,omitempty"`
	AssignedTo     any            `json:"assignedTo,omitempty"`
	CleanupPending bool           `json:"cleanupPending,omitempty"`
	Service        *llmStatusView `json:"llmservice,omitempty"`
}

// llmStatusView is the operator's status, in place of status.yaml.
// Phase is swiss's word for the row (uninstalling while the object is being
// deleted). OperatorPhase is status.phase as the operator wrote it.
type llmStatusView struct {
	Phase         string           `json:"phase,omitempty"`
	OperatorPhase string           `json:"operatorPhase,omitempty"`
	Message       string           `json:"message,omitempty"`
	Revision      int64            `json:"revision,omitempty"`
	Conditions    []llmCondition   `json:"conditions,omitempty"`
	Deletion      *llmDeletionView `json:"deletion,omitempty"`
}

// llmDeletionView is status.deletion. Swiss passes through what the operator
// reports and does not include the operator's internal timestamps.
type llmDeletionView struct {
	Stage         string           `json:"stage,omitempty"`
	Outcome       string           `json:"outcome,omitempty"`
	PodsRemaining int              `json:"podsRemaining,omitempty"`
	Deadline      metav1.Time      `json:"deadline,omitempty,omitzero"`
	StartedAt     metav1.Time      `json:"startedAt,omitempty,omitzero"`
	Message       string           `json:"message,omitempty"`
	Pods          []llmDeletionPod `json:"pods,omitempty"`
	ForceDeleted  []string         `json:"forceDeleted,omitempty"`
}

type llmDeletionPod struct {
	Name              string      `json:"name,omitempty"`
	Phase             string      `json:"phase,omitempty"`
	Node              string      `json:"node,omitempty"`
	DeletionTimestamp metav1.Time `json:"deletionTimestamp,omitempty,omitzero"`
	Grace             int         `json:"grace,omitempty"`
	Stuck             bool        `json:"stuck,omitempty"`
}

type llmCondition struct {
	Type    string `json:"type"`
	Status  string `json:"status,omitempty"`
	Reason  string `json:"reason,omitempty"`
	Message string `json:"message,omitempty"`
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := contextWithTimeout(r, 30*time.Second)
	defer cancel()

	ns, release := r.PathValue("namespace"), r.PathValue("release")
	b, cleanup, berr := s.backendFor(ctx, ns, release)
	if berr != nil {
		writeError(w, http.StatusBadGateway, berr.Error())
		return
	}
	// An LLMService reports status.helm off the object, so skip the helm release lookup.
	var rel *cluster.Release
	if b == nil || b.Name() != backendLLMSVC {
		var err error
		rel, err = s.releaseRecord(ctx, ns, release)
		if err != nil {
			writeError(w, http.StatusBadGateway, err.Error())
			return
		}
	}

	out := releaseStatus{Release: release, Namespace: ns}
	var p *plan.Plan
	if b != nil && b.Name() == backendLLMSVC {
		out.Backend = backendLLMSVC
		out.CleanupPending = cleanup
		if cleanup {
			out.Warning = "helm plan ConfigMap is still present; clean-up is unfinished"
		}
		resolved, err := s.resolveNamespace(ctx, ns, release)
		if err != nil {
			writeError(w, http.StatusBadGateway, err.Error())
			return
		}
		u, err := s.llms.Get(ctx, resolved, release)
		if err != nil {
			writeError(w, http.StatusBadGateway, err.Error())
			return
		}
		out.UID = string(u.GetUID())
		out.Annotations = extensionAnnotations(u)
		out.Exists = true
		var obj *llmsvc.LLMService
		if decoded, err := llmsvc.FromUnstructured(u); err == nil {
			obj = decoded
			if obj.Status != nil {
				out.Service = llmStatusFrom(obj.Status)
				if obj.Status.Helm != nil {
					out.Revision = int(obj.Status.Helm.Revision)
					out.HelmStatus = obj.Status.Helm.Status
				}
			}
		}
		if llmDeleting(u, obj) {
			out.Exists = true
			if out.Service == nil {
				out.Service = &llmStatusView{}
			}
			out.Service.Phase = phaseUninstalling
		}
		out.Plan = llmPlanStatus(u, obj)
		out.External = llmsvc.IsExternal(u)
		if decoded, err := llmsvc.ToPlan(u); err == nil {
			p = decoded
			out.EditedInPlace = llmsvc.EditedInPlace(u, decoded)
		}
	} else if rel != nil {
		out.Exists, out.Revision, out.HelmStatus = true, rel.Revision, rel.Status
		if st := parseStatus(rel.SwissStatus); st.Phase != "" {
			out.Plan = &st
		}
		if b != nil && b.Name() == backendHelm || len(rel.SwissFiles) > 0 {
			out.Backend = backendHelm
		}
		p, _ = planOf(rel)
	}

	// The chart labels engine pods app=<release>-<chart> (a mock engine runs on
	// another engine's chart); without a stored plan the chart is unknown, so
	// fall back to the helm instance label.
	selector := "app.kubernetes.io/instance=" + release
	if p != nil {
		selector = fmt.Sprintf("app=%s-%s", release, p.Chart.Name)
		out.Route = routeOf(p)
		out.Model = servedName(p)
		out.Drift = s.releaseDigestDrift(ctx, p)
		if prof, err := s.Profile(ctx); err == nil {
			out.URL = prof.Route.ModelURL(out.Route)
			out.AuthHeader = prof.Route.Auth.HeaderName()
			out.AuthPrefix = prof.Route.Auth.KeyPrefix()
		}
	}
	pods, err := s.probe.Pods(ctx, ns, selector)
	if err != nil {
		if out.Warning != "" {
			out.Warning += "; " + err.Error()
		} else {
			out.Warning = err.Error()
		}
	}
	out.Pods = pods
	out.Total = len(pods)
	for _, p := range pods {
		if p.Ready {
			out.Ready++
		}
	}
	// An llmsvc Plan is derived, not the helm plan's record: llmUninstalling is its trigger.
	helmUninstalling := out.Backend != backendLLMSVC && out.Plan != nil && out.Plan.Phase == phaseUninstalling
	if helmUninstalling || s.llmUninstalling(ns, release) {
		s.reapRelease(ctx, ns, release)
	}
	writeJSON(w, http.StatusOK, out)
}

// llmPlanStatus is planStatus for an llmsvc release, in helm's phases, so a
// client asks one field whether the last apply finished. A status the operator
// wrote for an older generation describes the apply before this one.
func llmPlanStatus(u *unstructured.Unstructured, obj *llmsvc.LLMService) *planStatus {
	if obj == nil && !llmDeleting(u, nil) {
		return nil
	}
	ann := u.GetAnnotations()
	st := &planStatus{Action: ann[llmsvc.AnnAction], Note: ann[llmsvc.AnnNote]}
	switch {
	case llmDeleting(u, obj):
		st.Phase = phaseUninstalling
	case obj.Status == nil || obj.Status.ObservedGeneration < u.GetGeneration():
		st.Phase = phaseApplying
	case obj.Status.Phase == llmsvc.PhaseApplied:
		st.Phase = phaseApplied
	case obj.Status.Phase == llmsvc.PhaseFailed:
		st.Phase, st.Error = phaseFailed, obj.Status.Message
	default:
		st.Phase = phaseApplying
	}
	if obj != nil && obj.Status != nil && obj.Status.Helm != nil {
		st.Revision = int(obj.Status.Helm.Revision)
	}
	return st
}

func llmStatusFrom(st *llmsvc.Status) *llmStatusView {
	v := &llmStatusView{
		Phase: st.Phase, OperatorPhase: st.Phase, Message: st.Message,
		Deletion: deletionView(st.Deletion),
	}
	if st.Helm != nil {
		v.Revision = st.Helm.Revision
	}
	for _, c := range st.Conditions {
		v.Conditions = append(v.Conditions, llmCondition{
			Type: c.Type, Status: string(c.Status), Reason: c.Reason, Message: c.Message,
		})
	}
	return v
}

// llmDeleting is an LLMService the operator has been asked to remove, either
// because the delete is already stamped or because status.phase says so.
func llmDeleting(u *unstructured.Unstructured, obj *llmsvc.LLMService) bool {
	if u != nil && !u.GetDeletionTimestamp().IsZero() {
		return true
	}
	return obj != nil && obj.Status != nil && obj.Status.Phase == llmsvc.PhaseDeleting
}

func uninstallDrift(stage string) string {
	if stage == "" {
		return "uninstall in progress"
	}
	return "uninstall in progress: " + stage
}

func deletionStage(v *llmDeletionView) string {
	if v == nil {
		return ""
	}
	return v.Stage
}

func deletionView(d *llmsvc.DeletionStatus) *llmDeletionView {
	if d == nil {
		return nil
	}
	v := &llmDeletionView{
		Stage: d.Stage, Outcome: d.Outcome, PodsRemaining: d.PodsRemaining,
		Deadline: d.Deadline, StartedAt: d.StartedAt, Message: d.Message,
		ForceDeleted: d.ForceDeleted,
	}
	if len(d.Pods) == 0 {
		return v
	}
	v.Pods = make([]llmDeletionPod, len(d.Pods))
	for i, p := range d.Pods {
		v.Pods[i] = llmDeletionPod{
			Name: p.Name, Phase: p.Phase, Node: p.Node,
			DeletionTimestamp: p.DeletionTimestamp, Grace: p.Grace, Stuck: p.Stuck,
		}
	}
	return v
}

// releaseDigestDrift compares the digest this release pinned with the digest
// its catalog now publishes for that same version and variant. A catalog that
// cannot be read leaves the warning empty: status is polled, and a dead
// catalog must not fail the page.
func (s *Server) releaseDigestDrift(ctx context.Context, p *plan.Plan) string {
	repo, err := s.ReleaseCatalog(ctx, p.Source.CatalogName, p.Source.Catalog)
	if err != nil {
		return ""
	}
	cat, err := s.openCatalog(ctx, repo.URL, repo.SchemaVersion)
	if err != nil {
		return ""
	}
	// A plan from the other schema pinned a different kind of file -- a version
	// file or a variant file -- so its digest says nothing about this catalog's,
	// however its version and variant line up. A site switching a catalog to v2
	// is a migration, not a rewrite.
	if planSchema(p) != cat.Schema() {
		return ""
	}
	return digestDrift(cat, p.Source.Model, p.Source.Version, p.Source.Variant, p.Source.Digest)
}

func planSchema(p *plan.Plan) string {
	if p.Source.Schema == catalog.SchemaV2 {
		return catalog.SchemaV2
	}
	return catalog.SchemaV1
}

// entrypointAuth is the per-request half of the entrypoint credentials: an
// operator testing a key that is not the one in the site profile, or a header
// the profile does not carry. Never echoed back in a result.
type entrypointAuth struct {
	APIKey  string            `json:"apiKey,omitempty"`
	Headers map[string]string `json:"headers,omitempty"`
}

type probeResult struct {
	URL       string   `json:"url"`
	OK        bool     `json:"ok"`
	Status    int      `json:"status,omitempty"`
	LatencyMS int64    `json:"latencyMs"`
	Models    []string `json:"models,omitempty"`
	Error     string   `json:"error,omitempty"`
	Body      string   `json:"body,omitempty"`
	// SentHeaders names the headers the call carried, values omitted. Enough to
	// tell "the key was not sent" from "the key was wrong"; never the key.
	SentHeaders []string `json:"sentHeaders,omitempty"`
	// Curl is the request swissd sent, as a runnable line. The credential is a
	// shell variable in it, never the key.
	Curl string `json:"curl,omitempty"`
}

// handleProbe asks the entrypoint whether the model is actually servable.
//
// Through openresty rather than the pod: a ready pod behind a route that was
// never published serves nobody, and that gap is exactly what the ModelRoute
// plumbing exists to close. Nothing else in swiss checks it end to end.
func (s *Server) handleProbe(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := contextWithTimeout(r, 30*time.Second)
	defer cancel()

	var auth entrypointAuth
	// An empty body is a valid request: it means "use whatever the profile says".
	_ = json.NewDecoder(r.Body).Decode(&auth)

	ns, release := r.PathValue("namespace"), r.PathValue("release")
	p, err := s.currentPlan(ctx, ns, release)
	if err != nil {
		writeError(w, http.StatusNotFound, err.Error())
		return
	}
	ep, err := s.entrypoint(ctx, p, auth)
	if err != nil {
		writeError(w, http.StatusPreconditionFailed, err.Error())
		return
	}
	video := p.Engine == catalog.EngineVideo
	url := ep.url(probePath(p))

	res := probeResult{
		URL:         url,
		SentHeaders: sentHeaderNames(ep.header),
		Curl:        ep.curl(http.MethodGet, url, nil),
	}
	started := time.Now()
	body, code, err := httpGet(ctx, url, ep.header)
	res.LatencyMS = time.Since(started).Milliseconds()
	res.Status = code
	if err != nil {
		res.Error = err.Error()
		writeJSON(w, http.StatusOK, res)
		return
	}
	res.OK = code == http.StatusOK
	if video {
		if !res.OK {
			res.Body = snippet(body)
		}
		writeJSON(w, http.StatusOK, res)
		return
	}
	res.Models = modelIDs(body)
	if !res.OK || len(res.Models) == 0 {
		res.Body = snippet(body)
	}
	writeJSON(w, http.StatusOK, res)
}

// probePath is what the probe asks the entrypoint for. A video service has no
// model list; its readiness check is the one call that crosses the whole path,
// since the router hands /readyz to a job server, which answers 503 while its
// database is down.
func probePath(p *plan.Plan) string {
	if p.Engine == catalog.EngineVideo {
		return "/readyz"
	}
	return "/v1/models"
}

type chatRequest struct {
	// API selects the shape of the request: "chat" (/v1/chat/completions),
	// "completions" (/v1/completions), "messages" (/v1/messages) or
	// "responses" (/v1/responses).
	API    string `json:"api,omitempty"`
	Prompt string `json:"prompt,omitempty"`
	// Model overrides the served name taken from the plan, for the case where
	// the engine is serving under a name the plan does not predict.
	Model     string `json:"model,omitempty"`
	MaxTokens int    `json:"maxTokens,omitempty"`
	entrypointAuth
}

// chatUsage is the token accounting an engine reports, under one shape. It is
// omitted when the engine sent neither count.
type chatUsage struct {
	InputTokens  int `json:"inputTokens,omitempty"`
	OutputTokens int `json:"outputTokens,omitempty"`
}

type chatResult struct {
	URL       string `json:"url"`
	API       string `json:"api"`
	Model     string `json:"model,omitempty"`
	OK        bool   `json:"ok"`
	Status    int    `json:"status,omitempty"`
	LatencyMS int64  `json:"latencyMs"`
	Reply     string `json:"reply,omitempty"`
	// Reasoning is the thinking channel, which is where a reasoning model puts
	// everything it produced when the token budget ran out before the answer.
	Reasoning    string     `json:"reasoning,omitempty"`
	FinishReason string     `json:"finishReason,omitempty"`
	Usage        *chatUsage `json:"usage,omitempty"`
	Error        string     `json:"error,omitempty"`
	Body         string     `json:"body,omitempty"`
	SentHeaders  []string   `json:"sentHeaders,omitempty"`
	Curl         string     `json:"curl,omitempty"`
}

// handleChat sends a real inference request through the entrypoint.
//
// /v1/models, which handleProbe calls, proves the route resolves and the engine
// answers. It does not prove the model can generate a token: weights can be
// half-loaded, a tensor-parallel peer can be missing, and the model list still
// comes back. This is the check that costs a few tokens and actually answers
// the question, so it is manual rather than polled.
func (s *Server) handleChat(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := contextWithTimeout(r, 2*time.Minute)
	defer cancel()

	var req chatRequest
	// An empty body is a valid request: it means "just check it answers".
	_ = json.NewDecoder(r.Body).Decode(&req)
	if req.Prompt == "" {
		req.Prompt = "Reply with the single word: ok"
	}
	if req.MaxTokens <= 0 {
		req.MaxTokens = 32
	}
	if req.API == "" {
		req.API = "chat"
	}

	ns, release := r.PathValue("namespace"), r.PathValue("release")
	p, err := s.currentPlan(ctx, ns, release)
	if err != nil {
		writeError(w, http.StatusNotFound, err.Error())
		return
	}
	// A video release serves a job API: a chat call would fail and read as a
	// broken model.
	if p.Engine == catalog.EngineVideo {
		writeError(w, http.StatusBadRequest, "video releases have no chat API; use the readiness probe")
		return
	}
	ep, err := s.entrypoint(ctx, p, req.entrypointAuth)
	if err != nil {
		writeError(w, http.StatusPreconditionFailed, err.Error())
		return
	}

	model := req.Model
	if model == "" {
		model = servedName(p)
	}

	path, body, err := chatBody(req.API, model, req.Prompt, req.MaxTokens)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	res := chatResult{
		URL: ep.url(path), API: req.API, Model: model,
		SentHeaders: sentHeaderNames(ep.header),
	}
	res.Curl = ep.curl(http.MethodPost, res.URL, body)
	started := time.Now()
	raw, code, err := httpPostJSON(ctx, res.URL, body, ep.header)
	res.LatencyMS = time.Since(started).Milliseconds()
	res.Status = code
	if err != nil {
		res.Error = err.Error()
		writeJSON(w, http.StatusOK, res)
		return
	}
	applyChat(&res, req.API, code, raw)
	writeJSON(w, http.StatusOK, res)
}

// applyChat fills the parsed fields of one upstream response. A 200 carrying
// nothing generated is a failure; text that never left the thinking channel
// still came from a model that ran. Responses can report status "failed" on
// HTTP 200, and then the engine's message is the reason.
func applyChat(res *chatResult, api string, code int, raw []byte) {
	out := parseReply(api, raw)
	res.Reply, res.Reasoning, res.FinishReason, res.Usage = out.text, out.reasoning, out.finish, out.usage
	res.OK = code == http.StatusOK && !out.failed && (res.Reply != "" || res.Reasoning != "")
	if !res.OK {
		if out.errMsg != "" {
			res.Error = out.errMsg
		} else {
			res.Body = snippet(raw)
		}
	}
}

// call is the request a check makes: where it goes, what it carries, and which
// header holds the credential -- so the request can be shown without it.
type call struct {
	base   string
	header http.Header
	secret string // header name carrying the key, "" when none is sent
	shown  string // what that header prints as instead of the key
}

func (c call) url(path string) string { return c.base + path }

// curl is the request the server sent, as a line that can be run from a debug
// pod. The key is a shell variable rather than the value: a result names the
// headers it sent and never their values, and this is a result.
func (c call) curl(method, url string, body any) string {
	b := &strings.Builder{}
	b.WriteString("curl -sS")
	if method != http.MethodGet {
		fmt.Fprintf(b, " -X %s", method)
	}
	hdr := c.header.Clone()
	if hdr == nil {
		hdr = http.Header{}
	}
	if body != nil {
		hdr.Set("Content-Type", "application/json")
	}
	for _, name := range sentHeaderNames(hdr) {
		if c.secret != "" && name == http.CanonicalHeaderKey(c.secret) {
			// Double-quoted so the shell expands the variable. Inside single
			// quotes it would send the variable name itself, which looks like
			// it works and does not.
			fmt.Fprintf(b, " -H %s", shellExpand(name+": "+c.shown))
			continue
		}
		fmt.Fprintf(b, " -H %s", shellQuote(name+": "+hdr.Get(name)))
	}
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return ""
		}
		fmt.Fprintf(b, " -d %s", shellQuote(string(raw)))
	}
	fmt.Fprintf(b, " %s", shellQuote(url))
	return b.String()
}

// apiKeyVar is the shell variable the credential is left as.
const apiKeyVar = "$SWISS_API_KEY"

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// shellExpand quotes a value the shell must still expand a variable inside.
func shellExpand(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`, "`", "\\`").Replace(s) + `"`
}

// entrypoint is the openresty base URL for a release's route and the headers to
// call it with. Both checks go through the entrypoint rather than the pod: a
// ready pod behind an unpublished route serves nobody.
func (s *Server) entrypoint(ctx context.Context, p *plan.Plan, auth entrypointAuth) (call, error) {
	prof, err := s.Profile(ctx)
	if err != nil {
		return call{}, err
	}
	if prof.Route.NginxService == "" {
		return call{}, fmt.Errorf("site profile names no route.nginxService, so there is no entrypoint to ask")
	}
	svcNS, svcName, err := cluster.SplitRef(prof.Route.NginxService)
	if err != nil {
		return call{}, err
	}
	route := routeOf(p)
	if route == "" {
		if p.Engine == catalog.EngineVideo && routingOn(p) {
			return call{}, fmt.Errorf("this video release names no route (serviceId or modelRoute.nginx.route), so its chart publishes on a default of its own that swiss cannot address; upgrade it with a serviceId")
		}
		return call{}, fmt.Errorf("this release publishes no route")
	}
	port := prof.Route.NginxPort
	if port == 0 {
		port = 8080
	}
	hdr, err := s.entrypointHeaders(ctx, prof.Route.Auth, auth)
	if err != nil {
		return call{}, err
	}
	c := call{base: fmt.Sprintf("http://%s.%s.svc:%d/%s", svcName, svcNS, port, route), header: hdr}
	// Whatever ended up under the auth header name is treated as the
	// credential, including one the profile set statically.
	if name := prof.Route.Auth.HeaderName(); hdr.Get(name) != "" {
		c.secret, c.shown = name, prof.Route.Auth.KeyPrefix()+apiKeyVar
	}
	return c, nil
}

// entrypointHeaders resolves what the checks send: the site profile's static
// headers and its API key, with the request's own overriding both.
//
// The profile is a ConfigMap, so it names a Secret rather than holding the key.
// A request-supplied key wins outright -- that is what makes it possible to test
// a credential before writing it into the cluster.
func (s *Server) entrypointHeaders(ctx context.Context, cfg site.RouteAuth, req entrypointAuth) (http.Header, error) {
	hdr := http.Header{}
	for k, v := range cfg.Headers {
		hdr.Set(k, v)
	}
	for k, v := range req.Headers {
		hdr.Set(k, v)
	}

	key := req.APIKey
	if key == "" && cfg.SecretRef != "" {
		ref := cfg.SecretReference(s.namespace)
		data, err := s.probe.Secret(ctx, ref)
		if err != nil {
			return nil, fmt.Errorf("route.auth.secretRef %s: %w", ref, err)
		}
		name := cfg.SecretKey
		if name == "" {
			name = "apiKey"
		}
		if key = data[name]; key == "" {
			return nil, fmt.Errorf("secret %s has no key %q", ref, name)
		}
	}
	if key != "" {
		hdr.Set(cfg.HeaderName(), cfg.KeyPrefix()+key)
	}
	return hdr, nil
}

// sentHeaderNames is what a result may report: names, never values.
func sentHeaderNames(h http.Header) []string {
	out := make([]string, 0, len(h))
	for k := range h {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func chatBody(api, model, prompt string, maxTokens int) (string, any, error) {
	messages := []map[string]string{{"role": "user", "content": prompt}}
	switch api {
	case "chat":
		return "/v1/chat/completions", map[string]any{
			"model": model, "messages": messages, "max_tokens": maxTokens, "stream": false,
		}, nil
	case "completions":
		return "/v1/completions", map[string]any{
			"model": model, "prompt": prompt, "max_tokens": maxTokens, "stream": false,
		}, nil
	case "messages":
		return "/v1/messages", map[string]any{
			"model": model, "messages": messages, "max_tokens": maxTokens,
		}, nil
	case "responses":
		return "/v1/responses", map[string]any{
			"model": model, "input": prompt, "max_output_tokens": maxTokens, "stream": false,
		}, nil
	}
	return "", nil, fmt.Errorf("unknown api %q: want chat, completions, messages or responses", api)
}

// reply is what a check can report: the answer, the thinking channel it may
// have arrived in instead, and why generation stopped.
type reply struct {
	text      string
	reasoning string
	finish    string
	usage     *chatUsage
	// failed is a responses body whose status is "failed", which is not a
	// successful check even when the HTTP status is 200.
	failed bool
	errMsg string
}

// parseReply pulls the generated text out of whichever response shape came
// back. Both chat APIs put a reasoning model's output in a separate channel and
// leave the answer empty when the budget runs out mid-thought, so a check that
// reads only the answer reports a working model as broken.
//
// Decoded leniently: the point is to show the operator what the model said, and
// a field an engine spells differently should not read as a failed check.
func parseReply(api string, raw []byte) reply {
	if api == "responses" {
		return parseResponses(raw)
	}
	var doc struct {
		Choices []struct {
			Text         string `json:"text"`
			FinishReason string `json:"finish_reason"`
			Message      struct {
				Content json.RawMessage `json:"content"`
				// sglang and vllm spell the thinking channel differently.
				ReasoningContent string `json:"reasoning_content"`
				Reasoning        string `json:"reasoning"`
			} `json:"message"`
		} `json:"choices"`
		Content    json.RawMessage `json:"content"`
		StopReason string          `json:"stop_reason"`
		Usage      struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
			InputTokens      int `json:"input_tokens"`
			OutputTokens     int `json:"output_tokens"`
		} `json:"usage"`
	}
	_ = json.Unmarshal(raw, &doc)

	if api == "messages" {
		text, thinking := contentText(doc.Content)
		return reply{
			text: text, reasoning: thinking, finish: doc.StopReason,
			usage: chatUsageOf(doc.Usage.InputTokens, doc.Usage.OutputTokens),
		}
	}
	u := chatUsageOf(doc.Usage.PromptTokens, doc.Usage.CompletionTokens)
	for _, c := range doc.Choices {
		text, thinking := contentText(c.Message.Content)
		if text == "" {
			text = strings.TrimSpace(c.Text)
		}
		if thinking == "" {
			thinking = strings.TrimSpace(c.Message.ReasoningContent)
		}
		if thinking == "" {
			thinking = strings.TrimSpace(c.Message.Reasoning)
		}
		r := reply{text: text, reasoning: thinking, finish: c.FinishReason}
		if r != (reply{}) {
			r.usage = u
			return r
		}
	}
	return reply{usage: u}
}

// parseResponses reads an OpenAI Responses body. incomplete_details.reason is
// why a generation stopped short; status "failed" is an error even on HTTP 200.
func parseResponses(raw []byte) reply {
	var doc struct {
		Status            string `json:"status"`
		IncompleteDetails *struct {
			Reason string `json:"reason"`
		} `json:"incomplete_details"`
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
		Output []struct {
			Type    string `json:"type"`
			Summary []struct {
				Text string `json:"text"`
			} `json:"summary"`
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"output"`
		Usage struct {
			InputTokens  int `json:"input_tokens"`
			OutputTokens int `json:"output_tokens"`
		} `json:"usage"`
	}
	_ = json.Unmarshal(raw, &doc)
	var body, thought []string
	for _, item := range doc.Output {
		switch item.Type {
		case "message":
			for _, c := range item.Content {
				if c.Type == "output_text" {
					body = append(body, c.Text)
				}
			}
		case "reasoning":
			for _, s := range item.Summary {
				thought = append(thought, s.Text)
			}
			for _, c := range item.Content {
				thought = append(thought, c.Text)
			}
		}
	}
	finish := doc.Status
	if doc.IncompleteDetails != nil && doc.IncompleteDetails.Reason != "" {
		finish = doc.IncompleteDetails.Reason
	}
	r := reply{
		text:      strings.TrimSpace(strings.Join(body, "")),
		reasoning: strings.TrimSpace(strings.Join(thought, "")),
		finish:    finish,
		usage:     chatUsageOf(doc.Usage.InputTokens, doc.Usage.OutputTokens),
	}
	if doc.Status == "failed" {
		r.failed = true
		if doc.Error != nil {
			r.errMsg = strings.TrimSpace(doc.Error.Message)
		}
	}
	return r
}

func chatUsageOf(in, out int) *chatUsage {
	if in == 0 && out == 0 {
		return nil
	}
	return &chatUsage{InputTokens: in, OutputTokens: out}
}

// contentText reads a content field that is a string in one engine and a list
// of typed blocks in the next, keeping thinking blocks out of the answer.
func contentText(raw json.RawMessage) (text, thinking string) {
	if len(raw) == 0 {
		return "", ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return strings.TrimSpace(s), ""
	}
	var blocks []struct {
		Type     string `json:"type"`
		Text     string `json:"text"`
		Thinking string `json:"thinking"`
	}
	if json.Unmarshal(raw, &blocks) != nil {
		return "", ""
	}
	var body, thought []string
	for _, b := range blocks {
		switch {
		case b.Thinking != "":
			thought = append(thought, b.Thinking)
		case b.Type == "thinking" || b.Type == "reasoning":
			thought = append(thought, b.Text)
		case b.Text != "":
			body = append(body, b.Text)
		}
	}
	return strings.TrimSpace(strings.Join(body, "")), strings.TrimSpace(strings.Join(thought, ""))
}

// servedName is the name the engine answers to, which is model.name after the
// catalog's servedName projection -- not the catalog entry's own name.
func servedName(p *plan.Plan) string {
	if v, ok := values.Get(p.Values(), "model.name"); ok {
		if s, _ := v.(string); s != "" {
			return s
		}
	}
	return p.Source.Model
}

// routeOf is the path this release publishes, or "" when it publishes none.
// Compose writes every feature flag into the plan, so modelRoute.enabled is
// always there to read: without this check a release with routing off still
// reported a route, and the status page advertised a URL nothing serves.
//
// A video release whose values name no route (no serviceId, no
// modelRoute.nginx.route) publishes on its chart's own default, which swiss
// does not know: the release name would be a path the chart never serves, so
// it reports none, as compose writes no modelRoute.url for it.
func routeOf(p *plan.Plan) string {
	route, named := plan.NamedRouteOf(p.Values(), p.Release.Name)
	if !named && p.Engine == catalog.EngineVideo {
		return ""
	}
	return route
}

// routingOn reports whether the release's values leave routing on.
func routingOn(p *plan.Plan) bool {
	v, ok := values.Get(p.Values(), "modelRoute.enabled")
	if !ok {
		return true
	}
	on, _ := v.(bool)
	return on
}

func httpGet(ctx context.Context, url string, hdr http.Header) ([]byte, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, 0, err
	}
	copyHeader(req, hdr)
	resp, err := (&http.Client{Timeout: 20 * time.Second}).Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	return b, resp.StatusCode, err
}

// httpPostJSON is the chat check's transport. The timeout is generous because
// the first request against a freshly loaded model pays for a cold cache, and a
// check that times out at five seconds would report a healthy model as broken.
func httpPostJSON(ctx context.Context, url string, body any, hdr http.Header) ([]byte, int, error) {
	buf, err := json.Marshal(body)
	if err != nil {
		return nil, 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(buf))
	if err != nil {
		return nil, 0, err
	}
	copyHeader(req, hdr)
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: 110 * time.Second}).Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	return b, resp.StatusCode, err
}

func copyHeader(req *http.Request, hdr http.Header) {
	for k, vs := range hdr {
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
}

func modelIDs(body []byte) []string {
	var doc struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil
	}
	out := make([]string, 0, len(doc.Data))
	for _, d := range doc.Data {
		if d.ID != "" {
			out = append(out, d.ID)
		}
	}
	return out
}

func snippet(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) > 400 {
		return s[:400] + "…"
	}
	return s
}
