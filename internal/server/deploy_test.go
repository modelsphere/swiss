package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/modelsphere/swiss/internal/cluster"
	"github.com/modelsphere/swiss/internal/llmsvc"
	"github.com/modelsphere/swiss/internal/plan"
	"github.com/modelsphere/swiss/internal/store"
	"github.com/modelsphere/swiss/internal/values"
)

type fakeWriter struct {
	written map[string]map[string]string
	deleted []string
	secrets map[string]map[string]string
	labels  map[string]map[string]string
	// namespaces that exist. Consulted only when strictNS is set, so the tests
	// that do not care about namespaces are unaffected.
	namespaces map[string]bool
	strictNS   bool
	ensured    []string
	anns       map[string]map[string]string
}

// missingNS is the apiserver's own answer, so a test exercises the error the
// server actually gets rather than one shaped like it.
func (f *fakeWriter) missingNS(ref string) error {
	if !f.strictNS {
		return nil
	}
	ns, _, err := cluster.SplitRef(ref)
	if err != nil {
		return err
	}
	if f.namespaces[ns] {
		return nil
	}
	return apierrors.NewNotFound(schema.GroupResource{Resource: "namespaces"}, ns)
}

func (f *fakeWriter) EnsureNamespace(_ context.Context, name string) error {
	if f.namespaces == nil {
		f.namespaces = map[string]bool{}
	}
	f.namespaces[name] = true
	f.ensured = append(f.ensured, name)
	return nil
}

func (f *fakeWriter) PutConfigMap(_ context.Context, ref string, data, _, anns map[string]string) error {
	if err := f.missingNS(ref); err != nil {
		return err
	}
	if f.written == nil {
		f.written = map[string]map[string]string{}
	}
	f.written[ref] = cloneData(data)
	if f.anns == nil {
		f.anns = map[string]map[string]string{}
	}
	if len(anns) == 0 {
		delete(f.anns, ref)
	} else {
		f.anns[ref] = cloneData(anns)
	}
	return nil
}

func cloneData(m map[string]string) map[string]string {
	if m == nil {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func (f *fakeWriter) PutSecret(_ context.Context, ref string, data, labels map[string]string) error {
	if err := f.missingNS(ref); err != nil {
		return err
	}
	if f.secrets == nil {
		f.secrets, f.labels = map[string]map[string]string{}, map[string]map[string]string{}
	}
	f.secrets[ref], f.labels[ref] = data, labels
	return nil
}

func (f *fakeWriter) DeleteSecret(_ context.Context, ref string) error {
	f.deleted = append(f.deleted, ref)
	delete(f.secrets, ref)
	return nil
}

func (f *fakeWriter) DeleteConfigMap(_ context.Context, ref string) error {
	f.deleted = append(f.deleted, ref)
	delete(f.written, ref)
	return nil
}

func deployServer(t *testing.T, allow bool) (*httptest.Server, *Server) {
	t.Helper()
	return deployServerWith(t, liveProbe(), allow)
}

// livePlan composes a plan and renders it the way an apply writes it beside the
// release. Tests seed the cluster with this rather than the database, because
// the ConfigMap is where a release's plan lives -- seeding a table would test a
// path nothing reads.
// livePlan composes a plan and renders the directory an apply leaves beside the
// release -- which is what the plan ConfigMap holds, so tests seed the cluster
// with the same thing the cluster would have.
func livePlan(t *testing.T, req planRequest) (*plan.Plan, map[string]string) {
	t.Helper()
	s := New(testConfig("prod-b300"), fakeProbe(), discardLogger(), "test")
	p, err := s.compose(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	files, err := p.Files("")
	if err != nil {
		t.Fatal(err)
	}
	return p, files
}

func deployServerWith(t *testing.T, probe cluster.Probe, allow bool) (*httptest.Server, *Server) {
	t.Helper()
	cfg := testConfig("prod-b300")
	cfg.Server.AllowDeploy = allow
	s := New(cfg, probe, discardLogger(), "test")
	if allow {
		db, err := store.Open(filepath.Join(t.TempDir(), "swiss.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		s.SetStore(db)
		s.SetWriter(&fakeWriter{})
	}
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)
	return srv, s
}

func post(t *testing.T, srv *httptest.Server, path string, body any) (int, map[string]any) {
	t.Helper()
	b, _ := json.Marshal(body)
	resp, err := http.Post(srv.URL+path, "application/json", bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	return resp.StatusCode, out
}

// A read-only swissd must refuse every mutating endpoint, and say why.
func TestReadOnlyServerRefusesDeployEndpoints(t *testing.T) {
	srv, _ := deployServer(t, false)
	for _, p := range []string{"/api/plans", "/api/diff", "/api/apply", "/api/install"} {
		code, body := post(t, srv, p, map[string]any{"model": "qwen3.6-35b-a3b"})
		if code != http.StatusForbidden {
			t.Errorf("%s: status %d, want 403", p, code)
		}
		if body["error"] == "" {
			t.Errorf("%s: refusal should explain itself", p)
		}
	}
	// The read path is unaffected.
	if code, _ := get(t, srv, "/api/deployments"); code != 200 {
		t.Errorf("reads must keep working: %d", code)
	}
}

func TestPlanEndpointComposesAndStores(t *testing.T) {
	srv, s := deployServer(t, true)
	code, body := post(t, srv, "/api/plans", map[string]any{
		"model": "qwen3.6-35b-a3b", "release": "glm-53",
		"overrides": map[string]any{"replicaCount": 2},
	})
	if code != 200 {
		t.Fatalf("status %d: %v", code, body)
	}
	hash, _ := body["hash"].(string)
	if hash == "" {
		t.Fatal("no plan hash returned")
	}
	if _, err := s.store.Plan(context.Background(), hash); err != nil {
		t.Fatalf("plan was not stored: %v", err)
	}
}

// The form may set a key the model entry already set. It wins, because it
// merges later, and the plan reports it as shadowed rather than refusing it.
func TestPlanEndpointAcceptsCatalogOverrides(t *testing.T) {
	srv, _ := deployServer(t, true)
	code, body := post(t, srv, "/api/plans", map[string]any{
		"model":     "qwen3.6-35b-a3b",
		"serviceId": "r",
		"overrides": map[string]any{"extraArgs": []string{"--tp-size=2"}},
	})
	if code != 200 {
		t.Fatalf("status %d: %v", code, body)
	}
	if layerOf(body, "extraArgs") != "form" {
		t.Errorf("extraArgs should be attributed to the form, got %q", layerOf(body, "extraArgs"))
	}
}

func TestApplyNeedsAStoredPlan(t *testing.T) {
	srv, _ := deployServer(t, true)
	code, _ := post(t, srv, "/api/apply", map[string]any{"planHash": "sha256:nope"})
	if code != http.StatusNotFound {
		t.Fatalf("status %d, want 404", code)
	}
}

// glm-53 is live at revision 4 in the fake probe; install must refuse it, and a
// stale expectRevision must be refused too.
func TestApplyPreconditionsAreEnforcedByTheServer(t *testing.T) {
	srv, _ := deployServer(t, true)
	code, body := post(t, srv, "/api/plans", map[string]any{"model": "qwen3.6-35b-a3b", "release": "glm-53"})
	hash, _ := body["hash"].(string)
	if code != 200 || hash == "" {
		t.Fatalf("plan failed: %d %v", code, body)
	}

	code, out := post(t, srv, "/api/install", map[string]any{"planHash": hash})
	if code != http.StatusConflict {
		t.Errorf("install over a live release: status %d %v", code, out)
	}
	code, out = post(t, srv, "/api/apply", map[string]any{"planHash": hash, "expectRevision": 1})
	if code != http.StatusConflict {
		t.Errorf("stale revision: status %d %v", code, out)
	}
}

func TestApplyOnAMissingReleaseIsAConflict(t *testing.T) {
	srv, _ := deployServer(t, true)
	code, body := post(t, srv, "/api/plans", map[string]any{"model": "kimi-k2.5", "release": "not-live"})
	hash, _ := body["hash"].(string)
	if code != 200 || hash == "" {
		t.Fatalf("plan failed: %d %v", code, body)
	}
	code, out := post(t, srv, "/api/apply", map[string]any{"planHash": hash})
	if code != http.StatusConflict {
		t.Fatalf("status %d %v", code, out)
	}
}

// The deprecated path, kept working: createNamespace on the plan request is
// composed into the plan and its helmfile. applyFlags.createNamespace on the
// install is the replacement.
func TestCreateNamespaceIsComposedIntoThePlan(t *testing.T) {
	// A profile naming a chart repo, so the plan renders its helmfile: that
	// rendered document is what the plan view shows.
	probe := liveProbe()
	probe.Maps["swiss/site-profile"] = map[string]string{
		"profile.yaml": profileYAML + "chartRepo: oci://ghcr.io/modelsphere/charts\n",
	}
	srv, s := deployServerWith(t, probe, true)

	code, body := post(t, srv, "/api/plans", map[string]any{
		"model": "kimi-k2.5", "release": "not-live", "createNamespace": true,
	})
	hash, _ := body["hash"].(string)
	if code != 200 || hash == "" {
		t.Fatalf("plan failed: %d %v", code, body)
	}
	if body["createNamespace"] != true {
		t.Errorf("the composed plan must carry it: %v", body["createNamespace"])
	}
	// The rendered helmfile is what the plan view shows and what helm reads.
	if doc, _ := body["helmfile"].(string); !strings.Contains(doc, "createNamespace: true") {
		t.Errorf("the plan's helmfile must say so: %q", doc)
	}

	// And the stored plan an install runs from is that same document: the
	// workspace is materialised from it, helmDefaults included.
	stored, err := s.store.Plan(context.Background(), hash)
	if err != nil {
		t.Fatal(err)
	}
	rendered, err := stored.HelmfileDocument("")
	if err != nil {
		t.Fatal(err)
	}
	if !rendered.HelmDefaults.CreateNS {
		t.Error("it must reach helmDefaults, which is the only thing helm reads")
	}
}

// Nothing puts it into the plan unless the plan request does: not a flag on the
// apply, and not a form carried forward.
func TestCreateNamespaceIsOffUnlessComposed(t *testing.T) {
	srv, s := deployServer(t, true)
	_, body := post(t, srv, "/api/plans", map[string]any{"model": "qwen3.6-35b-a3b", "release": "glm-53"})
	hash, _ := body["hash"].(string)
	post(t, srv, "/api/apply", map[string]any{"planHash": hash, "createNamespace": true})

	if writtenPlan(t, s, "models", "glm-53").CreateNamespace {
		t.Error("an apply must not put it into the plan")
	}
}

// The mirror image of createNamespace: forcing is an apply-time choice, so it
// must be recorded beside the release and must not reach the plan. A plan that
// carried it would force again on every later apply and on any rollback that
// replays it -- and the plan is also the record of what was done.
func TestForceConflictsIsRecordedBesideTheReleaseNotInThePlan(t *testing.T) {
	srv, s := deployServer(t, true)
	_, body := post(t, srv, "/api/plans", map[string]any{"model": "qwen3.6-35b-a3b", "release": "glm-53"})
	hash, _ := body["hash"].(string)
	// The apply itself fails -- the test profile names no chart source -- but
	// the write-ahead that precedes it is what carries the record.
	post(t, srv, "/api/apply", map[string]any{"planHash": hash, "forceConflicts": true})

	files := writtenFiles(t, s, "models", "glm-53")
	if !strings.Contains(files["status.yaml"], "forced: true") {
		t.Errorf("a forced apply must say so beside the release: %q", files["status.yaml"])
	}
	if strings.Contains(files[plan.MetaFile], "force") {
		t.Errorf("the plan must not carry it: %q", files[plan.MetaFile])
	}
}

// And nothing turns it on by itself.
func TestForceConflictsIsOffUnlessAskedFor(t *testing.T) {
	srv, s := deployServer(t, true)
	_, body := post(t, srv, "/api/plans", map[string]any{"model": "qwen3.6-35b-a3b", "release": "glm-53"})
	hash, _ := body["hash"].(string)
	post(t, srv, "/api/apply", map[string]any{"planHash": hash})

	if status := writtenFiles(t, s, "models", "glm-53")["status.yaml"]; strings.Contains(status, "forced") {
		t.Errorf("an ordinary apply must record no forcing: %q", status)
	}
}

func writtenFiles(t *testing.T, s *Server, namespace, release string) map[string]string {
	t.Helper()
	w, ok := s.writer.(*fakeWriter)
	if !ok {
		t.Fatalf("writer is %T", s.writer)
	}
	ref := namespace + "/" + cluster.PlanConfigMapPrefix + release
	data, ok := w.written[ref]
	if !ok {
		t.Fatalf("no plan written at %s: %v", ref, w.written)
	}
	return data
}

func writtenPlan(t *testing.T, s *Server, namespace, release string) *plan.Plan {
	t.Helper()
	w, ok := s.writer.(*fakeWriter)
	if !ok {
		t.Fatalf("writer is %T", s.writer)
	}
	ref := namespace + "/" + cluster.PlanConfigMapPrefix + release
	data, ok := w.written[ref]
	if !ok {
		t.Fatalf("no plan written at %s: %v", ref, w.written)
	}
	p, err := plan.ParseYAML([]byte(data["plan.yaml"]))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestPlanConfigMapRefIsBesideTheRelease(t *testing.T) {
	cfg := testConfig("prod")
	cfg.Server.AllowDeploy = true
	s := New(cfg, liveProbe(), discardLogger(), "test")
	w := &fakeWriter{}
	s.SetWriter(w)

	p, err := s.compose(context.Background(), planRequest{Model: "qwen3.6-35b-a3b", Release: "glm-53"})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.writePlan(context.Background(), p, planStatus{Phase: phaseApplied, Revision: 4}); err != nil {
		t.Fatal(err)
	}
	ref := "models/" + cluster.PlanConfigMapPrefix + "glm-53"
	data, ok := w.written[ref]
	if !ok {
		t.Fatalf("want a plan at %s, got %v", ref, w.written)
	}
	// Stored as YAML, and readable back by the reconciliation view.
	sum, err := parsePlanSummary([]byte(data["plan.yaml"]))
	if err != nil {
		t.Fatal(err)
	}
	if sum.Model != "qwen3.6-35b-a3b" || sum.Hash != p.Hash {
		t.Fatalf("plan did not round trip: %+v", sum)
	}
	if !strings.Contains(data["status.yaml"], phaseApplied) {
		t.Fatalf("status not written alongside the plan: %q", data["status.yaml"])
	}
}

// A client annotation is stored on the plan, in plan.yaml, and on the plan
// ConfigMap. Omitting the field leaves all three without it.
func TestInstallPersistsAdditionalAnnotations(t *testing.T) {
	cfg := testConfig("prod")
	cfg.Server.AllowDeploy = true
	s := New(cfg, liveProbe(), discardLogger(), "test")
	w := &fakeWriter{}
	s.SetWriter(w)

	const raw = `[{ "key" : "storageKVOffload.mooncake.master", "value" : "10.0.0.1:50051" }]`
	p, err := s.compose(context.Background(), planRequest{
		Model: "qwen3.6-35b-a3b", Release: "glm-53",
		AdditionalAnnotations: map[string]string{llmsvc.AnnInputs: raw},
	})
	if err != nil {
		t.Fatal(err)
	}
	if p.AdditionalAnnotations[llmsvc.AnnInputs] != raw {
		t.Fatalf("plan annotations %v", p.AdditionalAnnotations)
	}
	ref := "models/" + cluster.PlanConfigMapPrefix + "glm-53"
	if err := s.writePlan(context.Background(), p, planStatus{Phase: phaseApplied}); err != nil {
		t.Fatal(err)
	}
	if got := w.anns[ref][llmsvc.AnnInputs]; got != raw {
		t.Fatalf("annotation %s", got)
	}
	back, err := plan.FromFiles(w.written[ref])
	if err != nil {
		t.Fatal(err)
	}
	if back.AdditionalAnnotations[llmsvc.AnnInputs] != raw {
		t.Fatalf("plan.yaml lost the annotation: %v", back.AdditionalAnnotations)
	}
	if err := back.VerifyHash(); err != nil {
		t.Fatal(err)
	}

	bare, err := s.compose(context.Background(), planRequest{Model: "qwen3.6-35b-a3b", Release: "glm-53"})
	if err != nil {
		t.Fatal(err)
	}
	if bare.AdditionalAnnotations != nil {
		t.Fatalf("omitted annotations were recorded: %v", bare.AdditionalAnnotations)
	}
	if bare.Hash != p.Hash {
		t.Fatal("additional annotations changed the plan hash")
	}
	if err := s.writePlan(context.Background(), bare, planStatus{Phase: phaseApplied}); err != nil {
		t.Fatal(err)
	}
	if _, ok := w.anns[ref][llmsvc.AnnInputs]; ok {
		t.Fatalf("omitted annotations left %s on the configmap", w.anns[ref][llmsvc.AnnInputs])
	}
}

func TestAdditionalAnnotationsRejectsDisallowedOrOversized(t *testing.T) {
	srv, s := deployServerWith(t, liveProbe(), true)
	w := s.writer.(*fakeWriter)
	bodies := []map[string]any{
		{"model": "qwen3.6-35b-a3b", "release": "glm-53", "additionalAnnotations": map[string]string{"other.example/x": "v"}},
		{"model": "qwen3.6-35b-a3b", "release": "glm-53", "additionalAnnotations": map[string]string{llmsvc.AnnInputs: strings.Repeat("x", 16*1024+1)}},
	}
	for _, body := range bodies {
		code, out := post(t, srv, "/api/plans", body)
		if code != http.StatusBadRequest {
			t.Fatalf("status %d %v", code, out)
		}
	}
	if len(w.written) != 0 || len(w.anns) != 0 {
		t.Fatalf("a refused annotation wrote %#v %#v", w.written, w.anns)
	}

	ok := strings.Repeat("y", 16*1024)
	code, out := post(t, srv, "/api/plans", map[string]any{
		"model": "qwen3.6-35b-a3b", "release": "glm-53",
		"additionalAnnotations": map[string]string{llmsvc.AnnInputs: ok},
	})
	if code != http.StatusOK {
		t.Fatalf("16 KiB exactly: status %d %v", code, out)
	}
	anns, _ := out["additionalAnnotations"].(map[string]any)
	if anns[llmsvc.AnnInputs] != ok {
		t.Fatal("a 16 KiB value was not kept")
	}
}

func TestUpgradeAdditionalAnnotationsKeepClearReplace(t *testing.T) {
	const raw = `[{ "key" : "k", "value" : "v" }]`
	probe := deployed(t, planRequest{
		Model: "qwen3.6-35b-a3b", Release: "r", ServiceID: "r",
		AdditionalAnnotations: map[string]string{llmsvc.AnnInputs: raw},
	})
	srv, s := deployServerWith(t, probe, true)

	code, up := post(t, srv, "/api/plans", map[string]any{"fromRelease": "r"})
	if code != http.StatusOK {
		t.Fatalf("keep: status %d %v", code, up)
	}
	anns, _ := up["additionalAnnotations"].(map[string]any)
	if anns[llmsvc.AnnInputs] != raw {
		t.Fatalf("omitted field did not keep the annotation: %v", up["additionalAnnotations"])
	}
	hash, _ := up["hash"].(string)

	code, up = post(t, srv, "/api/plans", map[string]any{
		"fromRelease":           "r",
		"additionalAnnotations": map[string]string{},
	})
	if code != http.StatusOK {
		t.Fatalf("clear: status %d %v", code, up)
	}
	if _, ok := up["additionalAnnotations"]; ok {
		t.Fatalf("empty annotations must be omitted, got %v", up["additionalAnnotations"])
	}
	if up["hash"] != hash {
		t.Fatal("clearing annotations changed the hash")
	}
	if stored, err := s.store.Plan(context.Background(), hash); err != nil || len(stored.AdditionalAnnotations) != 0 {
		t.Fatalf("stored plan after clear: err=%v anns=%v", err, stored)
	}

	const next = `[{ "key" : "k", "value" : "w" }]`
	code, up = post(t, srv, "/api/plans", map[string]any{
		"fromRelease":           "r",
		"additionalAnnotations": map[string]string{llmsvc.AnnInputs: next},
	})
	if code != http.StatusOK {
		t.Fatalf("replace: status %d %v", code, up)
	}
	anns, _ = up["additionalAnnotations"].(map[string]any)
	if anns[llmsvc.AnnInputs] != next {
		t.Fatalf("replacement did not win: %v", up["additionalAnnotations"])
	}
	if up["hash"] != hash {
		t.Fatal("replacing annotations changed the hash")
	}
	if stored, err := s.store.Plan(context.Background(), hash); err != nil || stored.AdditionalAnnotations[llmsvc.AnnInputs] != next {
		t.Fatalf("stored plan after replace: err=%v anns=%v", err, stored)
	}
}

// A fresh install has no release to carry annotations forward. Re-composing
// with only additionalAnnotations changed keeps the hash, and install reads
// the latest staged copy of that hash.
func TestInstallRecomposeStoresLatestAnnotations(t *testing.T) {
	probe := liveProbe()
	probe.Maps["swiss/site-profile"] = map[string]string{
		"profile.yaml": profileYAML + "chartRepo: oci://ghcr.io/modelsphere/charts\n",
	}
	srv, s := deployServerWith(t, probe, true)
	s.cfg.Server.HelmBin, s.cfg.Server.HelmfileBin = stubHelm(t, 0), stubHelm(t, 0)
	body := map[string]any{
		"model": "qwen3.6-35b-a3b", "release": "fresh-ann",
		"additionalAnnotations": map[string]string{llmsvc.AnnInputs: `[{ "key" : "k", "value" : "v" }]`},
	}
	code, out := post(t, srv, "/api/plans", body)
	if code != http.StatusOK {
		t.Fatalf("install plan: %d %v", code, out)
	}
	hash, _ := out["hash"].(string)

	const next = `[{ "key" : "k", "value" : "w" }]`
	body["additionalAnnotations"] = map[string]string{llmsvc.AnnInputs: next}
	code, out = post(t, srv, "/api/plans", body)
	if code != http.StatusOK {
		t.Fatalf("replan: %d %v", code, out)
	}
	if out["hash"] != hash {
		t.Fatalf("hash changed: %v vs %s", out["hash"], hash)
	}
	stored, err := s.store.Plan(context.Background(), hash)
	if err != nil || stored.AdditionalAnnotations[llmsvc.AnnInputs] != next {
		t.Fatalf("stored plan: err=%v anns=%v", err, stored)
	}

	if code, out = post(t, srv, "/api/install", map[string]any{"planHash": hash}); code != http.StatusOK {
		t.Fatalf("install: %d %v", code, out)
	}
	if got := writtenPlan(t, s, "models", "fresh-ann").AdditionalAnnotations[llmsvc.AnnInputs]; got != next {
		t.Fatalf("install read stale annotations: %s", got)
	}
}

// Write-ahead: nothing reaches the cluster when the plan cannot be recorded.
func TestApplyRefusesWhenThePlanCannotBeRecorded(t *testing.T) {
	cfg := testConfig("prod")
	cfg.Server.AllowDeploy = true
	s := New(cfg, liveProbe(), discardLogger(), "test")
	db, err := store.Open(filepath.Join(t.TempDir(), "swiss.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s.SetStore(db)
	s.SetWriter(failingWriter{})

	srv := httptest.NewServer(s.Handler())
	defer srv.Close()

	_, body := post(t, srv, "/api/plans", map[string]any{"model": "qwen3.6-35b-a3b", "release": "glm-53"})
	hash, _ := body["hash"].(string)
	code, out := post(t, srv, "/api/apply", map[string]any{"planHash": hash})
	if code != http.StatusInternalServerError {
		t.Fatalf("status %d %v", code, out)
	}
	if msg, _ := out["error"].(string); !strings.Contains(msg, "nothing applied") {
		t.Fatalf("the refusal must say nothing was applied: %q", msg)
	}
}

type failingWriter struct{}

func (failingWriter) EnsureNamespace(context.Context, string) error {
	return errors.New("forbidden")
}

func (failingWriter) PutConfigMap(context.Context, string, map[string]string, map[string]string, map[string]string) error {
	return errors.New("forbidden")
}

func (failingWriter) DeleteConfigMap(context.Context, string) error {
	return errors.New("forbidden")
}

func (failingWriter) PutSecret(context.Context, string, map[string]string, map[string]string) error {
	return errors.New("forbidden")
}

func (failingWriter) DeleteSecret(context.Context, string) error {
	return errors.New("forbidden")
}

// A closed browser tab must not reach the cluster. helmfile runs under
// exec.CommandContext, so an apply on the request's context is killed
// mid-upgrade when the client goes away -- and a half-applied helm upgrade
// leaves the release pending-upgrade, which nothing but a hand rollback clears.
func TestApplyOutlivesTheRequest(t *testing.T) {
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if cancelled.Err() == nil {
		t.Fatal("the parent should be cancelled")
	}

	ctx, done := detach(cancelled)
	defer done()

	if err := ctx.Err(); err != nil {
		t.Fatalf("the apply must survive the request: %v", err)
	}
	deadline, ok := ctx.Deadline()
	if !ok {
		t.Fatal("detaching must not mean running forever")
	}
	if d := time.Until(deadline); d <= 0 || d > applyBudget {
		t.Fatalf("deadline %s is not within the apply budget %s", d, applyBudget)
	}
}

// A diff changes nothing, so it is not an operation and gets no row: one entry
// per preview buried the applies. The apply is audited, failure included --
// that entry is the only record that anything was attempted.
func TestRunsAreRecorded(t *testing.T) {
	srv, s := deployServer(t, true)
	_, p := post(t, srv, "/api/plans", map[string]any{"model": "qwen3.6-35b-a3b", "release": "glm-53"})
	post(t, srv, "/api/diff", map[string]any{"model": "qwen3.6-35b-a3b", "release": "glm-53"})

	runs, err := s.store.Runs(context.Background(), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 0 {
		t.Fatalf("a diff must not be audited: %+v", runs)
	}

	// No chart source in the test profile, so the apply fails -- the audit
	// entry must still exist, carrying the error.
	post(t, srv, "/api/apply", map[string]any{"planHash": p["hash"]})

	runs, err = s.store.Runs(context.Background(), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) == 0 {
		t.Fatal("a failed apply must still be audited")
	}
	if runs[0].Action != "apply" || runs[0].Error == "" {
		t.Errorf("unexpected run: %+v", runs[0])
	}
}

func TestLocalPathIsAFormFieldAndServiceIDIsNotInjected(t *testing.T) {
	srv, _ := deployServer(t, true)
	code, body := post(t, srv, "/api/plans", map[string]any{
		"model":     "qwen3.6-35b-a3b",
		"release":   "fallback-qwen-01",
		"serviceId": "fallback-qwen-01",
		"localPath": "/mnt/disk1/models/moved",
	})
	if code != 200 {
		t.Fatalf("status %d: %v", code, body)
	}
	rel := body["release"].(map[string]any)
	if rel["name"] != "fallback-qwen-01" {
		t.Fatalf("release = %v", rel["name"])
	}
	if _, ok := planValues(body)["serviceId"]; ok {
		t.Errorf("serviceId was written into the plan: %v", planValues(body)["serviceId"])
	}
	if layerOf(body, "serviceId") != "" {
		t.Errorf("serviceId layer = %q, want it absent", layerOf(body, "serviceId"))
	}
	model := planValues(body)["model"].(map[string]any)
	if model["localPath"] != "/mnt/disk1/models/moved" {
		t.Errorf("localPath = %v", model["localPath"])
	}
	if layerOf(body, "model.localPath") != "form" {
		t.Errorf("localPath layer = %q, want form", layerOf(body, "model.localPath"))
	}
}

// The site mirrors the catalog's image; a deploy that must pull the original
// says so in the form layer, and the tag the catalog pins survives it.
func TestFormMayOverrideTheImageRepository(t *testing.T) {
	srv, _ := deployServer(t, true)
	code, body := post(t, srv, "/api/plans", map[string]any{
		"model": "qwen3.6-35b-a3b", "release": "r", "serviceId": "r",
		"overrides": map[string]any{"image": map[string]any{"repository": "docker.io/lmsysorg/sglang"}},
	})
	if code != 200 {
		t.Fatalf("status %d: %v", code, body)
	}
	image := planValues(body)["image"].(map[string]any)
	if image["repository"] != "docker.io/lmsysorg/sglang" {
		t.Errorf("repository = %v", image["repository"])
	}
	if image["tag"] == nil || image["tag"] == "" {
		t.Errorf("the catalog still pins the tag: %v", image)
	}
	if layerOf(body, "image.repository") != "form" {
		t.Errorf("the override belongs to the form layer, got %q", layerOf(body, "image.repository"))
	}
}

func TestLocalPathFallsBackToTheSiteTemplate(t *testing.T) {
	srv, _ := deployServer(t, true)
	_, body := post(t, srv, "/api/plans", map[string]any{"model": "kimi-k2.5"})
	if got := layerOf(body, "model.localPath"); got != "site" {
		t.Errorf("the template default must be attributed to the site, got %v", got)
	}
}

// A release whose last apply failed must not read as a healthy managed one.
func TestDeploymentsSurfaceTheApplyPhase(t *testing.T) {
	probe := fakeProbe()
	probe.Rel = []cluster.Release{{
		Name: "glm-53", Namespace: "models", Chart: "sglang-0.8.0",
		Status: "deployed", Revision: 4,
		SwissFiles:  map[string]string{"plan.yaml": "source:\n  model: qwen3.6-35b-a3b\n"},
		SwissStatus: []byte("phase: failed\nrevision: 4\nerror: chart not found\n"),
	}}
	srv := testServer(t, probe)
	_, body := get(t, srv, "/api/deployments")
	rows := body["deployments"].([]any)
	// A failed apply does not take the release out of the view: the plan is
	// right there beside it, which is the only thing listing depends on.
	if len(rows) != 1 {
		t.Fatalf("want the release listed, got %v", rows)
	}
	row := rows[0].(map[string]any)
	if row["phase"] != "failed" || row["drift"] == "" {
		t.Fatalf("a failed apply must be visible: %v", row)
	}
}

// An upgrade keeps the deploy inputs and moves only the catalog layer.
func TestUpgradeCarriesTheFormLayerForward(t *testing.T) {
	_, doc := livePlan(t, planRequest{
		Model: "qwen3.6-35b-a3b", Release: "fallback-qwen-01",
		ServiceID: "fallback-qwen-01",
		Overrides: values.Tree{"replicaCount": 3},
	})
	probe := liveProbe()
	probe.Rel = append(probe.Rel, cluster.Release{
		Name: "fallback-qwen-01", Namespace: "models",
		Status: "deployed", Revision: 1, SwissFiles: doc,
	})
	srv, _ := deployServerWith(t, probe, true)

	code, up := post(t, srv, "/api/plans", map[string]any{"fromRelease": "fallback-qwen-01"})
	if code != 200 {
		t.Fatalf("status %d: %v", code, up)
	}
	vals := planValues(up)
	if vals["replicaCount"] != float64(3) {
		t.Fatalf("form layer not carried: %v", vals)
	}
	if _, ok := layerDoc(up, "form")["serviceId"]; ok {
		t.Fatalf("upgrade injected serviceId: %v", layerDoc(up, "form"))
	}
	src := up["source"].(map[string]any)
	if src["model"] != "qwen3.6-35b-a3b" || src["variant"] != "sglang-tp2-h100" {
		t.Fatalf("model and variant should be carried too: %v", src)
	}
	if src["digest"] == "" {
		t.Error("the recomposed plan must carry the entry digest")
	}
}

func TestReleasePlanEndpoint(t *testing.T) {
	p, doc := livePlan(t, planRequest{Model: "kimi-k2.5", Release: "kimi-k25"})
	probe := liveProbe()
	probe.Rel = append(probe.Rel, cluster.Release{
		Name: "kimi-k25", Namespace: "models",
		Status: "deployed", Revision: 2, SwissFiles: doc,
	})
	srv, _ := deployServerWith(t, probe, true)

	code, cur := get(t, srv, "/api/releases/models/kimi-k25/plan")
	if code != 200 || cur["hash"] != p.Hash {
		t.Fatalf("status %d: %v", code, cur)
	}
	// A release swiss did not deploy has no plan to upgrade from.
	if code, _ := get(t, srv, "/api/releases/models/by-hand/plan"); code != 404 {
		t.Errorf("want 404 for an unmanaged release, got %d", code)
	}
}

// The form sends every flag; nothing is decided by a chart default.
func TestWebFeatureTogglesLandInThePlan(t *testing.T) {
	srv, _ := deployServer(t, true)
	code, body := post(t, srv, "/api/plans", map[string]any{
		"model": "glm5.1", "release": "r", "serviceId": "r",
		"overrides": map[string]any{
			"cart":           map[string]any{"enabled": false},
			"sloRequirement": map[string]any{"enabled": true},
			"modelRoute":     map[string]any{"enabled": true, "nginx": map[string]any{"route": "glm-5"}},
			"scaler":         map[string]any{"enabled": true, "maxReplicas": 6},
		},
	})
	if code != 200 {
		t.Fatalf("status %d: %v", code, body)
	}
	vals := planValues(body)
	for feature, want := range map[string]bool{
		"cart": false, "sloRequirement": true, "modelRoute": true, "scaler": true,
	} {
		got := vals[feature].(map[string]any)["enabled"]
		if got != want {
			t.Errorf("%s.enabled = %v, want %v", feature, got, want)
		}
	}
	if got := layerOf(body, "cart.enabled"); got != "form" {
		t.Errorf("an explicit choice belongs to the form, got %v", got)
	}
}

// The web sends a flag for every feature it shows, so each one must be
// form-settable. serviceMonitor was wholly site-owned and rejected the request.
func TestEveryToggledFeatureIsFormSettable(t *testing.T) {
	srv, _ := deployServer(t, true)
	code, body := post(t, srv, "/api/plans", map[string]any{
		"model": "glm5.1", "release": "r", "serviceId": "r",
		"overrides": map[string]any{
			"cart":           map[string]any{"enabled": true},
			"modelRoute":     map[string]any{"enabled": false},
			"sloRequirement": map[string]any{"enabled": true},
			"serviceMonitor": map[string]any{"enabled": true},
			"scaler":         map[string]any{"enabled": false},
		},
	})
	if code != 200 {
		t.Fatalf("status %d: %v", code, body)
	}
	vals := planValues(body)
	if vals["serviceMonitor"].(map[string]any)["enabled"] != true {
		t.Errorf("serviceMonitor.enabled did not take: %v", vals["serviceMonitor"])
	}
}

// The advanced section is a values fragment typed by hand. It is parsed on the
// server so there is one parser for it.
func TestAdvancedOverridesYAML(t *testing.T) {
	srv, _ := deployServer(t, true)
	code, body := post(t, srv, "/api/plans", map[string]any{
		"model": "glm5.1", "release": "r", "serviceId": "r",
		"overridesYAML": "nodeSelector:\n  pool: gpu\ntolerations:\n  - key: gpu\n    operator: Exists\npriorityClassName: high\n",
	})
	if code != 200 {
		t.Fatalf("status %d: %v", code, body)
	}
	vals := planValues(body)
	if vals["nodeSelector"].(map[string]any)["pool"] != "gpu" {
		t.Errorf("nodeSelector not merged: %v", vals["nodeSelector"])
	}
	if len(vals["tolerations"].([]any)) != 1 || vals["priorityClassName"] != "high" {
		t.Errorf("advanced fragment not merged: %v", vals)
	}
	if layerOf(body, "priorityClassName") != "form" {
		t.Error("hand-typed overrides belong to the form layer")
	}
}

func TestAdvancedOverridesMaySetACatalogKey(t *testing.T) {
	srv, _ := deployServer(t, true)
	code, body := post(t, srv, "/api/plans", map[string]any{
		"model": "glm5.1", "release": "r", "serviceId": "r",
		"overridesYAML": "extraArgs:\n  - --tp-size=8\n",
	})
	if code != 200 {
		t.Fatalf("a catalog key typed by hand is allowed now: %d %v", code, body)
	}
	if layerOf(body, "extraArgs") != "form" {
		t.Errorf("extraArgs should be attributed to the form, got %q", layerOf(body, "extraArgs"))
	}
}

func TestAdvancedOverridesRejectBadYAML(t *testing.T) {
	srv, _ := deployServer(t, true)
	if code, _ := post(t, srv, "/api/plans", map[string]any{
		"model": "glm5.1", "release": "r", "overridesYAML": "nodeSelector: [unclosed",
	}); code != http.StatusBadRequest {
		t.Fatalf("want 400, got %d", code)
	}
}

func TestStatusReportsPodReadiness(t *testing.T) {
	probe := liveProbe()
	probe.Pod = []cluster.Pod{
		{Name: "glm-53-abc", Phase: "Running", Ready: false, AgeSecond: 700},
		{Name: "glm-53-def", Phase: "Running", Ready: true},
	}
	srv := testServer(t, probe)
	code, body := get(t, srv, "/api/releases/models/glm-53/status")
	if code != 200 {
		t.Fatalf("status %d: %v", code, body)
	}
	if body["ready"].(float64) != 1 || body["total"].(float64) != 2 {
		t.Fatalf("readiness not counted: %v", body)
	}
	if body["exists"] != true || body["revision"].(float64) != 4 {
		t.Errorf("helm state missing: %v", body)
	}
}

// The check goes through the entrypoint, not the pod: a ready pod behind an
// unpublished route serves nobody.
func TestProbeNeedsAnEntrypointAndARoute(t *testing.T) {
	_, doc := livePlan(t, planRequest{Model: "glm5.1", Release: "r", ServiceID: "r"})
	probe := liveProbe()
	probe.Rel = append(probe.Rel, cluster.Release{
		Name: "r", Namespace: "models", Status: "deployed", Revision: 1, SwissFiles: doc,
	})
	srv, _ := deployServerWith(t, probe, true)
	// profileYAML names no route.nginxService.
	code, out := post(t, srv, "/api/releases/models/r/probe", map[string]any{})
	if code != http.StatusPreconditionFailed {
		t.Fatalf("want 412, got %d %v", code, out)
	}
	if msg, _ := out["error"].(string); !strings.Contains(msg, "nginxService") {
		t.Errorf("the refusal should name what is missing: %q", msg)
	}
}

// Everything needed to see and upgrade a release sits beside it in the cluster,
// so a swissd with no database at all can still do both. Losing the database
// costs the operation log and nothing else.
func TestUpgradeNeedsNoDatabase(t *testing.T) {
	_, planYAML := livePlan(t, planRequest{
		Model: "glm5.1", Release: "glm-53", ServiceID: "glm-53",
		Overrides: values.Tree{"replicaCount": 3},
	})

	probe := fakeProbe()
	probe.Rel = []cluster.Release{{
		Name: "glm-53", Namespace: "models", Chart: "sglang-0.7.0",
		Status: "deployed", Revision: 4, SwissFiles: planYAML,
	}}
	cfg := testConfig("prod-b300")
	cfg.Server.AllowDeploy = true
	s := New(cfg, probe, discardLogger(), "test") // no SetStore
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()

	code, cur := get(t, srv, "/api/releases/models/glm-53/plan")
	if code != 200 {
		t.Fatalf("the plan beside the release must be readable: %d %v", code, cur)
	}
	if cur["source"].(map[string]any)["model"] != "glm5.1" {
		t.Fatalf("plan did not round trip from the ConfigMap: %v", cur["source"])
	}

	code, up := post(t, srv, "/api/plans", map[string]any{"fromRelease": "glm-53"})
	if code != 200 {
		t.Fatalf("upgrade must recompose with no database rows: %d %v", code, up)
	}
	vals := planValues(up)
	if vals["replicaCount"] != float64(3) {
		t.Fatalf("the form layer did not survive the cluster round trip: %v", vals)
	}
	if _, ok := layerDoc(up, "form")["serviceId"]; ok {
		t.Fatalf("upgrade injected serviceId: %v", layerDoc(up, "form"))
	}
}

// The database is not a record of what is deployed. When it holds a plan for a
// release anyway -- a staged plan that was never applied, or one left by an
// apply that failed after the cluster changed -- the ConfigMap beside the
// release is what every reader must report.
func TestTheClusterWinsOverTheDatabase(t *testing.T) {
	_, running := livePlan(t, planRequest{
		Model: "glm5.1", Release: "glm-53", ServiceID: "glm-53",
		Overrides: values.Tree{"replicaCount": 3},
	})
	probe := fakeProbe()
	probe.Rel = []cluster.Release{{
		Name: "glm-53", Namespace: "models", Chart: "sglang-0.8.0",
		Status: "deployed", Revision: 4, SwissFiles: running,
	}}
	srv, s := deployServerWith(t, probe, true)

	// Stage a different plan for the same release, the way composing one does.
	_, staged := post(t, srv, "/api/plans", map[string]any{
		"model": "glm5.1", "release": "glm-53", "serviceId": "glm-53",
		"overrides": map[string]any{"replicaCount": 9},
	})
	if _, err := s.store.Plan(context.Background(), staged["hash"].(string)); err != nil {
		t.Fatalf("the staged plan should be in the database: %v", err)
	}

	code, cur := get(t, srv, "/api/releases/models/glm-53/plan")
	if code != 200 {
		t.Fatalf("status %d: %v", code, cur)
	}
	if got := planValues(cur)["replicaCount"]; got != float64(3) {
		t.Fatalf("replicaCount = %v, want the cluster's 3 -- the database was read as truth", got)
	}

	// And the recompose an upgrade starts from must be the running plan too.
	_, up := post(t, srv, "/api/plans", map[string]any{"fromRelease": "glm-53"})
	if got := planValues(up)["replicaCount"]; got != float64(3) {
		t.Fatalf("upgrade carried forward %v, want the cluster's 3", got)
	}
}
