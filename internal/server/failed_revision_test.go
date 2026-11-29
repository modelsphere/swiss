package server

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelsphere/swiss/internal/cluster"
	"github.com/modelsphere/swiss/internal/llmsvc"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// helmSpy fails Release. The LLMService lock is metadata.generation, so a
// status, diff, apply, rollback or autoscale of one must not read a helm secret
// to fill or compare that token. Install still looks a name up; these tests
// do not install.
type helmSpy struct {
	cluster.Probe
	calls atomic.Int32
}

func (h *helmSpy) Release(context.Context, string, string) (*cluster.Release, error) {
	h.calls.Add(1)
	return nil, fmt.Errorf("helm lookup is not the llmsvc lock")
}

func watchHelm(s *Server) *helmSpy {
	spy := &helmSpy{Probe: s.probe}
	s.probe = spy
	return spy
}

// llmGenerationCase is one row of the LLMService lock. expectRevision carries
// metadata.generation. The runner, the baseline and the assertions live below
// the table. toRevision 0 means the history revision (helmRev).
type llmGenerationCase struct {
	name           string
	base           llmBaseline
	expectRevision int
	sendRevision   bool
	force          bool
	rollback       bool
	toRevision     int
	want           int
	err            string
}

func TestLLMGenerationIsTheApplyLock(t *testing.T) {
	const (
		moved  = "moved from generation 2 to 3"
		behind = "observedGeneration 2 is behind generation 3"
		helm4  = "moved from generation 4 to 3"
		helm5  = "moved from generation 5 to 3"
	)
	pending := "release models/" + llmRelease + " is Pending: wait for the operator to finish"
	applying := "release models/" + llmRelease + " is Applying: wait for the operator to finish"
	// A failed helm secret sits beside every row. It must not become the token.
	secret := &cluster.Release{Name: llmRelease, Namespace: "models", Status: "failed", Revision: 5}
	failed := llmBaseline{
		phase: llmsvc.PhaseFailed, helmRev: 4, helmStat: "deployed",
		gen: 3, observed: 3, observedSet: true, secret: secret,
	}
	for _, c := range []llmGenerationCase{
		{name: "matching generation allows a failed apply", base: withOp(failed, true), sendRevision: true, expectRevision: 3, force: true, want: 200},
		{name: "stale generation conflicts", base: failed, sendRevision: true, expectRevision: 2, want: 409, err: moved},
		{name: "forceConflicts does not skip a stale generation", base: failed, sendRevision: true, expectRevision: 2, force: true, want: 409, err: moved},
		{name: "last-success helm revision conflicts", base: failed, sendRevision: true, expectRevision: 4, want: 409, err: helm4},
		{name: "helm secret revision conflicts", base: failed, sendRevision: true, expectRevision: 5, want: 409, err: helm5},
		{name: "observedGeneration behind is in progress", base: behindBaseline(secret), sendRevision: true, expectRevision: 3, want: 409, err: behind},
		{name: "forceConflicts does not skip observedGeneration behind", base: behindBaseline(secret), sendRevision: true, expectRevision: 3, force: true, want: 409, err: behind},
		{name: "phase Pending is in progress", base: phaseBaseline(llmsvc.PhasePending, secret), sendRevision: true, expectRevision: 3, force: true, want: 409, err: pending},
		{name: "phase Applying is in progress", base: phaseBaseline(llmsvc.PhaseApplying, secret), sendRevision: true, expectRevision: 3, force: true, want: 409, err: applying},
		{name: "omitted expectRevision does not skip Applying", base: phaseBaseline(llmsvc.PhaseApplying, secret), want: 409, err: applying},
		{name: "Applied with observedGeneration caught up is not in progress", base: withOp(phaseBaseline(llmsvc.PhaseApplied, secret), true), sendRevision: true, expectRevision: 3, want: 200},
		{name: "omitted expectRevision asserts nothing", base: withOp(failed, true), want: 200},
		{name: "rollback matches generation", base: withOp(failed, true), rollback: true, sendRevision: true, expectRevision: 3, want: 200},
		{name: "rollback stale generation", base: failed, rollback: true, sendRevision: true, expectRevision: 2, want: 409, err: moved},
		{name: "rollback last-success helm revision conflicts", base: failed, rollback: true, sendRevision: true, expectRevision: 4, want: 409, err: helm4},
		{name: "rollback omitted expectRevision asserts nothing", base: withOp(failed, true), rollback: true, want: 200},
		{name: "rollback while Applying", base: phaseBaseline(llmsvc.PhaseApplying, secret), rollback: true, sendRevision: true, expectRevision: 3, want: 409, err: applying},
		{name: "rollback while observedGeneration is behind", base: behindBaseline(secret), rollback: true, sendRevision: true, expectRevision: 3, want: 409, err: behind},
		// History is keyed by helm revision 4. Sending the generation as toRevision finds no snapshot.
		{name: "toRevision selects helm history, not generation", base: failed, rollback: true, toRevision: 3, sendRevision: true, expectRevision: 3, want: 404, err: ".v3"},
	} {
		t.Run(c.name, func(t *testing.T) {
			runLLMGenerationCase(t, c)
		})
	}
}

func withOp(b llmBaseline, operator bool) llmBaseline {
	b.operator = operator
	return b
}

func phaseBaseline(phase string, secret *cluster.Release) llmBaseline {
	return llmBaseline{
		phase: phase, helmRev: 4, helmStat: "deployed",
		gen: 3, observed: 3, observedSet: true, secret: secret,
	}
}

func behindBaseline(secret *cluster.Release) llmBaseline {
	return llmBaseline{
		phase: llmsvc.PhaseFailed, helmRev: 4, helmStat: "deployed",
		gen: 3, observed: 2, observedSet: true, secret: secret,
	}
}

func runLLMGenerationCase(t *testing.T, c llmGenerationCase) {
	t.Helper()
	rig, hash, spy := seedLLMBaseline(t, c.base)
	if c.rollback {
		seedArchive(t, rig, hash, int(c.base.helmRev))
		assertPreview(t, revisionDiff(t, rig, int(c.base.helmRev)), c.base)
	}
	assertPreview(t, applyDiff(t, rig, hash), c.base)
	assertStatus(t, rig, c.base)
	assertCurrentRevision(t, rig, int(c.base.helmRev), c.base.secret)

	code, out := post(t, rig.srv, applyPath(c), applyBody(hash, c))
	text := errText(out)
	if code != c.want || (c.err != "" && !strings.Contains(text, c.err)) {
		t.Fatalf("status %d %q, want %d %q", code, text, c.want, c.err)
	}
	if strings.Contains(text, "helm rollback") {
		t.Fatalf("error tells the operator to helm rollback: %q", text)
	}
	if n := spy.calls.Load(); n != 0 {
		t.Fatalf("helm Release calls %d, want 0", n)
	}
}

func applyPath(c llmGenerationCase) string {
	if c.rollback {
		return "/api/releases/models/" + llmRelease + "/rollback"
	}
	return "/api/apply"
}

func applyBody(hash string, c llmGenerationCase) map[string]any {
	body := map[string]any{}
	if c.rollback {
		to := int(c.base.helmRev)
		if c.toRevision != 0 {
			to = c.toRevision
		}
		body["toRevision"] = to
	} else {
		body["planHash"] = hash
	}
	if c.sendRevision {
		body["expectRevision"] = c.expectRevision
	}
	if c.force {
		body["applyFlags"] = map[string]any{"forceConflicts": true}
	}
	return body
}

func applyDiff(t *testing.T, rig *llmRig, hash string) map[string]any {
	t.Helper()
	code, out := post(t, rig.srv, "/api/diff", map[string]any{"planHash": hash})
	if code != 200 {
		t.Fatalf("diff %d %v", code, out)
	}
	return out
}

func revisionDiff(t *testing.T, rig *llmRig, rev int) map[string]any {
	t.Helper()
	path := fmt.Sprintf("/api/releases/models/%s/revisions/%d/diff", llmRelease, rev)
	code, out := post(t, rig.srv, path, map[string]any{})
	if code != 200 {
		t.Fatalf("revision diff %d %v", code, out)
	}
	return out
}

func assertPreview(t *testing.T, out map[string]any, b llmBaseline) {
	t.Helper()
	gen, ok := out["generation"]
	if !ok || asNum(gen) != int(b.gen) || asNum(out["revision"]) != int(b.helmRev) || out["exists"] != true {
		t.Fatalf("preview generation %v revision %v exists %v, want %d %d true", gen, out["revision"], out["exists"], b.gen, b.helmRev)
	}
	if b.secret != nil && asNum(out["revision"]) == b.secret.Revision {
		t.Fatalf("preview revision came from the helm secret: %v", out["revision"])
	}
}

func assertStatus(t *testing.T, rig *llmRig, b llmBaseline) {
	t.Helper()
	code, st := get(t, rig.srv, "/api/releases/models/"+llmRelease+"/status")
	if code != 200 {
		t.Fatalf("status %d %v", code, st)
	}
	if asNum(st["generation"]) != int(b.gen) || asNum(st["revision"]) != int(b.helmRev) || st["helmStatus"] != b.helmStat {
		t.Fatalf("status generation %v revision %v helmStatus %v, want %d %d %s", st["generation"], st["revision"], st["helmStatus"], b.gen, b.helmRev, b.helmStat)
	}
	ps, _ := st["planStatus"].(map[string]any)
	svc, _ := st["llmservice"].(map[string]any)
	if asNum(ps["revision"]) != int(b.helmRev) || asNum(svc["revision"]) != int(b.helmRev) {
		t.Fatalf("recorded revision plan %v service %v, want %d", ps["revision"], svc["revision"], b.helmRev)
	}
}

func assertCurrentRevision(t *testing.T, rig *llmRig, want int, secret *cluster.Release) {
	t.Helper()
	code, body := get(t, rig.srv, "/api/releases/models/"+llmRelease+"/revisions")
	if code != 200 {
		t.Fatalf("revisions %d %v", code, body)
	}
	rows, _ := body["revisions"].([]any)
	current := 0
	saw := false
	for _, raw := range rows {
		row := raw.(map[string]any)
		rev := asNum(row["revision"])
		if secret != nil && rev == secret.Revision && row["current"] == true {
			t.Fatalf("helm secret marked current: %v", row)
		}
		if row["current"] == true {
			if saw {
				t.Fatalf("two current rows: %v", body["revisions"])
			}
			saw = true
			current = rev
		}
	}
	if current != want {
		t.Fatalf("current %d, want %d (%v)", current, want, body["revisions"])
	}
}

func seedArchive(t *testing.T, rig *llmRig, hash string, rev int) {
	t.Helper()
	p, err := rig.s.store.Plan(t.Context(), hash)
	if err != nil {
		t.Fatal(err)
	}
	files, err := p.Files("")
	if err != nil {
		t.Fatal(err)
	}
	rig.probe.Secrets[archiveRef("models", llmRelease, rev)] = files
}

// A failed latest helm attempt is the live revision, and the lock.
func TestHelmFailedRevisionIsTheApplyLock(t *testing.T) {
	probe := liveProbe()
	probe.Maps["swiss/site-profile"]["profile.yaml"] += "chartRepo: oci://ghcr.io/modelsphere/charts\n"
	const ns, release = "models", "glm-53"
	for i := range probe.Rel {
		if probe.Rel[i].Namespace == ns && probe.Rel[i].Name == release {
			probe.Rel[i].Revision = 5
			probe.Rel[i].Status = "failed"
		}
	}
	srv, s := deployServerWith(t, &probe, true)
	bin, _ := recordHelmfile(t)
	s.cfg.Server.HelmBin, s.cfg.Server.HelmfileBin = stubHelm(t, 0), bin

	code, body := post(t, srv, "/api/plans", map[string]any{
		"model": "qwen3.6-35b-a3b", "release": release, "serviceId": release,
	})
	hash, _ := body["hash"].(string)
	if code != 200 || hash == "" {
		t.Fatalf("plan %d %v", code, body)
	}
	code, diff := post(t, srv, "/api/diff", map[string]any{"planHash": hash})
	if _, ok := diff["generation"]; ok || code != 200 || asNum(diff["revision"]) != 5 || diff["exists"] != true {
		t.Fatalf("diff %d %v", code, diff)
	}
	code, st := get(t, srv, "/api/releases/"+ns+"/"+release+"/status")
	if code != 200 || asNum(st["revision"]) != 5 || st["helmStatus"] != "failed" || st["generation"] != nil {
		t.Fatalf("status %d %v", code, st)
	}
	code, out := post(t, srv, "/api/apply", map[string]any{"planHash": hash, "expectRevision": 5})
	if code != 200 {
		t.Fatalf("apply %d %v", code, out)
	}
	code, out = post(t, srv, "/api/apply", map[string]any{
		"planHash": hash, "expectRevision": 4, "applyFlags": map[string]any{"forceConflicts": true},
	})
	if code != 409 || !strings.Contains(errText(out), "moved from revision 4 to 5") {
		t.Fatalf("stale force %d %v", code, out)
	}
	for i := range probe.Rel {
		if probe.Rel[i].Namespace == ns && probe.Rel[i].Name == release {
			probe.Rel[i].Status = "pending-upgrade"
		}
	}
	code, out = post(t, srv, "/api/apply", map[string]any{
		"planHash": hash, "expectRevision": 5, "applyFlags": map[string]any{"forceConflicts": true},
	})
	if code != 409 || !strings.Contains(errText(out), "pending-upgrade") {
		t.Fatalf("pending force %d %v", code, out)
	}
}

// A failed PD scale leaves status.helm on the last success. The next autoscale
// apply locks metadata.generation and does not read the helm secret.
func TestAutoscaleRetriesAFailedLLMReleaseAtTheLiveRevision(t *testing.T) {
	const ns, release = "models", "pd"
	dec := decisionServer(t, ns, release, 1)
	p, _ := pdPlan(t, ns, release, release, 2, true, false, boolPtr(true), "v2")

	probe := llmProbe()
	setDecisionProfile(probe, dec.URL)
	probe.Maps["swiss/site-profile"]["profile.yaml"] += "pdScale:\n  deferTimeoutSeconds: 600\n"
	probe.Deps = readyRouters(ns, release, 2)
	probe.DSs = map[string]cluster.DisaggregatedSet{ns + "/" + release: readyDS(2)}
	probe.Rel = []cluster.Release{{
		Name: release, Namespace: ns, Status: "failed", Revision: 5,
	}}
	rig := startRig(t, probe, true, true, backendLLMSVC)
	spy := watchHelm(rig.s)

	u, err := llmsvc.FromPlan(p, "install", "seed")
	if err != nil {
		t.Fatal(err)
	}
	u.SetGeneration(1)
	if err := unstructured.SetNestedMap(u.Object, map[string]any{
		"observedGeneration": int64(1),
		"phase":              llmsvc.PhaseFailed,
		"message":            "scale failed",
		"helm":               map[string]any{"revision": int64(4), "status": "deployed"},
	}, "status"); err != nil {
		t.Fatal(err)
	}
	if _, err := rig.c.Create(t.Context(), u); err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 10, 31, 12, 0, 0, 0, time.UTC)
	rig.s.now = func() time.Time { return now }
	logs := captureLog(rig.s)

	rig.s.autoscaleTick(t.Context())
	st, ok := rig.s.autoscaleStateOf(ns, release)
	if !ok || st.Outcome != outcomeHeld || st.Hold != "release failed" {
		t.Fatalf("first tick ok=%v %+v log=%s", ok, st, logs)
	}

	now = now.Add(11 * time.Minute)
	rig.s.autoscaleTick(t.Context())
	st, ok = rig.s.autoscaleStateOf(ns, release)
	if !ok || st.Outcome != outcomeScaledDown || st.Error != "" {
		t.Fatalf("retry ok=%v %+v log=%s", ok, st, logs)
	}
	if strings.Contains(logs.String(), "moved from generation") || strings.Contains(logs.String(), "moved from revision") {
		t.Fatalf("retry conflicted: %s", logs)
	}
	if n := spy.calls.Load(); n != 0 {
		t.Fatalf("helm Release calls %d, want 0", n)
	}
	got, err := rig.c.Get(t.Context(), ns, release)
	if err != nil {
		t.Fatal(err)
	}
	if got.GetAnnotations()[llmsvc.AnnAction] != "autoscale" {
		t.Fatalf("action %q log=%s", got.GetAnnotations()[llmsvc.AnnAction], logs)
	}
}

type llmBaseline struct {
	operator bool
	secret   *cluster.Release
	phase    string
	helmRev  int64
	helmStat string
	// gen is metadata.generation. 0 means 1.
	gen int64
	// observed is status.observedGeneration when observedSet is set.
	// Otherwise it equals gen, which is caught up.
	observed    int64
	observedSet bool
}

func seedLLMBaseline(t *testing.T, b llmBaseline) (*llmRig, string, *helmSpy) {
	t.Helper()
	probe := llmProbe()
	if b.secret != nil {
		probe.Rel = []cluster.Release{*b.secret}
	}
	rig := startRig(t, probe, true, b.operator, backendLLMSVC)
	u := llmObject("models", llmRelease, map[string]string{
		llmsvc.AnnProfile: "prod", llmsvc.AnnAction: "apply",
	})
	gen := b.gen
	if gen == 0 {
		gen = 1
	}
	observed := gen
	if b.observedSet {
		observed = b.observed
	}
	u.SetGeneration(gen)
	u.Object["status"] = map[string]any{
		"observedGeneration": observed,
		"phase":              b.phase,
		"message":            "scale failed",
		"helm":               map[string]any{"revision": b.helmRev, "status": b.helmStat},
		"history":            []any{map[string]any{"revision": b.helmRev, "hash": "sha256:old"}},
	}
	if _, err := rig.c.Create(t.Context(), u); err != nil {
		t.Fatal(err)
	}
	hash := rig.storePlan(t, map[string]any{
		"release": llmRelease, "overrides": map[string]any{"replicaCount": 2},
	})
	bin, _ := recordHelmfile(t)
	rig.s.cfg.Server.HelmBin = stubHelm(t, 0)
	rig.s.cfg.Server.HelmfileBin = bin
	return rig, hash, watchHelm(rig.s)
}
