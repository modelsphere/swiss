package server

import (
	"fmt"
	"maps"
	"strings"
	"testing"

	"github.com/modelsphere/swiss/internal/cluster"
	"github.com/modelsphere/swiss/internal/llmsvc"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8stesting "k8s.io/client-go/testing"
)

const (
	testExternalPrefix     = "example.modelsphere.dev/"
	testExternalAssignment = testExternalPrefix + "assignment"
)

func thirdPartyOwnedService() *unstructured.Unstructured {
	u := llmObject("models", "demo-baseline", map[string]string{llmsvc.AnnProfile: "prod"})
	u.SetUID("child-uid")
	u.SetResourceVersion("17")
	controller := true
	u.SetOwnerReferences([]metav1.OwnerReference{{
		APIVersion: testExternalPrefix + "v1alpha1",
		Kind:       "Experiment",
		Name:       "demo",
		UID:        "parent-uid",
		Controller: &controller,
	}})
	u.SetLabels(map[string]string{
		testExternalPrefix + "owner-name":      "demo",
		testExternalPrefix + "owner-namespace": "models",
		testExternalPrefix + "owner-uid":       "parent-uid",
	})
	u.Object["status"] = map[string]any{
		"observedGeneration": int64(1),
		"phase":              "Applied",
		"helm":               map[string]any{"revision": int64(1), "status": "deployed"},
	}
	return u
}

func assertOnlyExtensionAnnotations(t *testing.T, path string, body map[string]any) {
	t.Helper()
	for _, key := range []string{"managedBy", "assignedTo", "ownerReferences", "labels"} {
		if _, exists := body[key]; exists {
			t.Fatalf("%s unexpectedly exposed %s: %v", path, key, body)
		}
	}
	for k := range body {
		if k == "canaryState" {
			t.Fatalf("%s unexpectedly exposed %s: %v", path, k, body)
		}
	}
	m, ok := body["annotations"].(map[string]any)
	if !ok {
		return
	}
	for k := range m {
		if !strings.HasPrefix(k, llmsvc.SwissExtensionAnnotationPrefix) || len(k) == len(llmsvc.SwissExtensionAnnotationPrefix) {
			t.Fatalf("%s unexpectedly exposed non-extension annotation %q: %v", path, k, body)
		}
	}
}

func TestLLMDeleteUsesObservedIdentity(t *testing.T) {
	rig := startRig(t, llmProbe(), true, false, backendLLMSVC)
	u := llmObject("models", "ordinary", nil)
	u.SetUID("original-child")
	u.SetResourceVersion("17")
	if _, err := rig.c.Create(t.Context(), u); err != nil {
		t.Fatal(err)
	}
	code, body := del(t, rig.srv, "/api/releases/models/ordinary")
	if code != 200 {
		t.Fatalf("ordinary service: %d %v", code, body)
	}
	found := false
	for _, action := range rig.dyn.Actions() {
		if action.GetVerb() != "delete" {
			continue
		}
		found = true
		pre := action.(k8stesting.DeleteAction).GetDeleteOptions().Preconditions
		if pre == nil || pre.UID == nil || *pre.UID != "original-child" || pre.ResourceVersion == nil || *pre.ResourceVersion != "17" {
			t.Fatalf("delete did not protect identity: %+v", pre)
		}
	}
	if !found {
		t.Fatal("ordinary service was not deleted")
	}
}

func TestLLMUninstallConflictRecovery(t *testing.T) {
	for _, tc := range []struct {
		name             string
		status, attempts int
		code             string
	}{
		{"status update", 200, 2, ""},
		{"repeated conflict", 409, 2, ""},
		{"metadata update", 200, 2, ""},
		{"replacement", 409, 1, ""},
		{"gone", 404, 1, ""},
		{"read failure", 502, 1, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			probe := llmProbe()
			labels := map[string]map[string]string{}
			seedLLMPlan(t, &probe, labels, &uninstallCase{Namespace: "models", Release: "ordinary"})
			ref := planRef("models", "ordinary")
			before := maps.Clone(probe.Maps[ref])
			rig := startRig(t, probe, true, false, backendLLMSVC)
			base := rig.s.probe.(*cluster.Fake)
			rig.s.SetWriter(&llmMirrorWriter{fakeWriter: rig.w, probe: base, labels: labels})
			u := llmObject("models", "ordinary", nil)
			u.SetUID("original")
			u.SetResourceVersion("17")
			if _, err := rig.c.Create(t.Context(), u); err != nil {
				t.Fatal(err)
			}
			attempts := 0
			gr := schema.GroupResource{Group: llmsvc.Group, Resource: llmsvc.Resource}
			rig.dyn.PrependReactor("delete", "llmservices", func(a k8stesting.Action) (bool, runtime.Object, error) {
				attempts++
				pre := a.(k8stesting.DeleteAction).GetDeleteOptions().Preconditions
				rv := "17"
				if attempts == 2 {
					rv = "18"
				}
				if pre == nil || pre.UID == nil || *pre.UID != "original" || pre.ResourceVersion == nil || *pre.ResourceVersion != rv {
					t.Errorf("attempt %d: unsafe delete preconditions %+v", attempts, pre)
				}
				if attempts > 1 && tc.name != "repeated conflict" {
					return false, nil, nil
				}
				fresh := u.DeepCopy()
				fresh.SetResourceVersion("18")
				fresh.Object["status"] = map[string]any{"phase": "Applied", "observedGeneration": int64(1)}
				switch tc.name {
				case "metadata update":
					fresh.SetAnnotations(map[string]string{testExternalAssignment: `{"name":"demo","role":"arm"}`})
					fresh.SetOwnerReferences(thirdPartyOwnedService().GetOwnerReferences())
				case "replacement":
					fresh.SetUID("replacement")
				case "gone":
					if err := rig.dyn.Tracker().Delete(llmsvc.GVR, "models", "ordinary"); err != nil {
						t.Error(err)
					}
					return true, nil, apierrors.NewConflict(gr, "ordinary", fmt.Errorf("stale"))
				case "read failure":
					rig.dyn.PrependReactor("get", "llmservices", func(k8stesting.Action) (bool, runtime.Object, error) {
						return true, nil, apierrors.NewForbidden(gr, "ordinary", fmt.Errorf("access revoked"))
					})
				}
				if err := rig.dyn.Tracker().Update(llmsvc.GVR, fresh, "models"); err != nil {
					t.Error(err)
				}
				return true, nil, apierrors.NewConflict(gr, "ordinary", fmt.Errorf("stale"))
			})
			code, body := del(t, rig.srv, "/api/releases/models/ordinary")
			if code != tc.status || (tc.code != "" && body["code"] != tc.code) {
				t.Fatalf("status %d: %v", code, body)
			}
			if attempts != tc.attempts {
				t.Fatalf("delete attempts %d, want %d", attempts, tc.attempts)
			}
			if tc.status == 200 {
				if runs := rig.runs(t); len(runs) != 1 || runs[0].Error != "" {
					t.Fatalf("successful retry audit: %+v", runs)
				}
				return
			}
			if !maps.Equal(base.Maps[ref], before) {
				t.Fatalf("plan not restored: %v", base.Maps[ref])
			}
			if labels[ref][cluster.LabelPhase] != "" {
				t.Fatalf("phase label not restored: %v", labels[ref])
			}
			if runs := rig.runs(t); len(runs) != 0 {
				t.Fatalf("rejected deletion recorded as uninstall: %+v", runs)
			}
			if rig.s.llmUninstalling("models", "ordinary") {
				t.Fatal("rejected deletion still tracked")
			}
		})
	}
}

func TestLLMExtensionAnnotationsOnlyOnDeploymentsAndStatus(t *testing.T) {
	rig := startRig(t, llmProbe(), true, false, backendLLMSVC)
	u := thirdPartyOwnedService()
	labels := u.GetLabels()
	labels[llmsvc.SwissAnnotationPrefix+"phase"] = "applied"
	u.SetLabels(labels)
	anns := u.GetAnnotations()
	anns[llmsvc.AnnInputs] = `[{"key":"k","value":"v"}]`
	anns[testExternalAssignment] = `{"name":"demo","role":"arm"}`
	anns[llmsvc.SwissExtensionAnnotationPrefix] = "bare-prefix-ignored"
	extKey := llmsvc.SwissExtensionAnnotationPrefix + "example"
	anns[extKey] = `{"role":"arm"}`
	u.SetAnnotations(anns)
	if _, err := rig.c.Create(t.Context(), u); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/api/deployments", "/api/releases/models/demo-baseline/status"} {
		code, body := get(t, rig.srv, path)
		if code != 200 {
			t.Fatalf("%s: %d %v", path, code, body)
		}
		if path == "/api/deployments" {
			body = body["deployments"].([]any)[0].(map[string]any)
		}
		assertOnlyExtensionAnnotations(t, path, body)
		if body["uid"] != "child-uid" {
			t.Fatalf("%s missing uid: %v", path, body)
		}
		gotAnns, _ := body["annotations"].(map[string]any)
		if gotAnns[extKey] != `{"role":"arm"}` || len(gotAnns) != 1 {
			t.Fatalf("%s unexpected annotations: %v", path, body)
		}
	}
}

func TestExtensionAnnotationsFollowLiveUpdates(t *testing.T) {
	rig := startRig(t, llmProbe(), true, false, backendLLMSVC)
	u := thirdPartyOwnedService()
	u.SetLabels(nil)
	u.SetOwnerReferences(nil)
	live, err := rig.c.Create(t.Context(), u)
	if err != nil {
		t.Fatal(err)
	}
	controller := true
	extKey := llmsvc.SwissExtensionAnnotationPrefix + "example"
	swissAnn := llmsvc.SwissAnnotationPrefix + "note"
	for _, step := range []struct {
		extVal   string
		setNoise bool
	}{
		{"", false},
		{`{"state":"referenced"}`, true},
		{`{"state":"owned"}`, true},
		{"", true},
		{"", false},
	} {
		if step.setNoise {
			live.SetLabels(map[string]string{
				llmsvc.SwissAnnotationPrefix + "phase": "applied",
				testExternalPrefix + "owner-name":      "demo",
			})
			live.SetOwnerReferences([]metav1.OwnerReference{{
				APIVersion: testExternalPrefix + "v1alpha1",
				Kind:       "Experiment",
				Name:       "demo",
				UID:        "parent-uid",
				Controller: &controller,
			}})
		} else {
			live.SetLabels(nil)
			live.SetOwnerReferences(nil)
		}
		anns := live.GetAnnotations()
		if step.extVal != "" {
			anns[extKey] = step.extVal
		} else {
			delete(anns, extKey)
		}
		if step.setNoise {
			anns[swissAnn] = "internal-note"
			anns[testExternalAssignment] = "active"
		} else {
			delete(anns, swissAnn)
			delete(anns, testExternalAssignment)
		}
		live.SetAnnotations(anns)
		live, err = rig.c.Update(t.Context(), live)
		if err != nil {
			t.Fatal(err)
		}
		for _, path := range []string{"/api/deployments", "/api/releases/models/demo-baseline/status"} {
			code, body := get(t, rig.srv, path)
			if code != 200 {
				t.Fatalf("%s: %d %v", path, code, body)
			}
			if path == "/api/deployments" {
				body = body["deployments"].([]any)[0].(map[string]any)
			}
			assertOnlyExtensionAnnotations(t, path, body)
			gotAnns, _ := body["annotations"].(map[string]any)
			if step.extVal == "" {
				if len(gotAnns) != 0 {
					t.Fatalf("%s expected no annotations, got %v", path, body)
				}
			} else if gotAnns[extKey] != step.extVal || len(gotAnns) != 1 {
				t.Fatalf("%s annotations mismatch (want %q): %v", path, step.extVal, body)
			}
		}
	}
}

func TestUpgradeAndRollbackPreserveThirdPartyLayersOnWrite(t *testing.T) {
	rig := startRig(t, llmProbe(), true, true, backendLLMSVC)
	bin, _ := recordHelmfile(t)
	rig.s.cfg.Server.HelmBin, rig.s.cfg.Server.HelmfileBin = stubHelm(t, 0), bin
	// Initial deploy of a standard catalog release.
	hash1 := rig.storePlan(t, map[string]any{"release": "glm"})
	code, body := post(t, rig.srv, "/api/install", map[string]any{"planHash": hash1})
	if code != 200 {
		t.Fatalf("install: %d %v", code, body)
	}

	// Simulate an external controller appending a non-Swiss layer and extension
	// annotation onto the live LLMService.
	live, err := rig.c.Get(t.Context(), "models", "glm")
	if err != nil {
		t.Fatal(err)
	}
	obj, err := llmsvc.FromUnstructured(live)
	if err != nil {
		t.Fatal(err)
	}
	obj.Spec.Layers = append(obj.Spec.Layers, llmsvc.Layer{
		Name:   "external-override",
		Values: map[string]any{"scaler": map[string]any{"enabled": false}},
	})
	extKey := llmsvc.SwissExtensionAnnotationPrefix + "example"
	const extVal = `{"state":"referenced"}`
	if obj.Annotations == nil {
		obj.Annotations = map[string]string{}
	}
	obj.Annotations[extKey] = extVal
	patched, err := llmsvc.ToUnstructured(obj)
	if err != nil {
		t.Fatal(err)
	}
	patched.SetResourceVersion(live.GetResourceVersion())
	if _, err := rig.c.Update(t.Context(), patched); err != nil {
		t.Fatal(err)
	}

	// Read path returns unlimited unknown layers and preserves order.
	readCode, readBody := get(t, rig.srv, "/api/releases/models/glm/plan")
	if readCode != 200 {
		t.Fatalf("read plan: %d %v", readCode, readBody)
	}
	readLayers, _ := readBody["layers"].(map[string]any)
	if _, ok := readLayers["external-override"]; !ok {
		t.Fatalf("read plan dropped non-Swiss layer: %v", readBody)
	}
	readOrder, _ := readBody["layerOrder"].([]any)
	if len(readOrder) == 0 || readOrder[len(readOrder)-1] != "external-override" {
		t.Fatalf("expected non-Swiss layer last in read layerOrder, got %v", readOrder)
	}

	// Write compose path stays strictly scoped to Swiss layers.
	upCode, upBody := post(t, rig.srv, "/api/plans", map[string]any{
		"fromRelease": "glm",
		"namespace":   "models",
		"overrides":   map[string]any{"replicaCount": 3},
		"editsYAML":   "extraArgs:\n  - --keep-me\n",
	})
	if upCode != 200 {
		t.Fatalf("upgrade plan: %d %v", upCode, upBody)
	}
	upLayers, _ := upBody["layers"].(map[string]any)
	if _, ok := upLayers["external-override"]; ok {
		t.Fatalf("POST /api/plans should not compose non-Swiss layer: %v", upBody)
	}
	if _, ok := upBody["layerOrder"]; ok {
		t.Fatalf("canonical Swiss-only plan should omit layerOrder: %v", upBody)
	}

	// Applying the upgrade preserves the live non-Swiss layer and extension annotation at the write boundary.
	upHash, _ := upBody["hash"].(string)
	diffCode, diffBody := post(t, rig.srv, "/api/diff", map[string]any{"planHash": upHash})
	if diffCode != 200 {
		t.Fatalf("diff: %d %v", diffCode, diffBody)
	}
	applyCode, applyBody := post(t, rig.srv, "/api/apply", map[string]any{
		"planHash":       upHash,
		"expectRevision": asNum(diffBody["revision"]),
	})
	if applyCode != 200 {
		t.Fatalf("apply: %d %v", applyCode, applyBody)
	}
	afterUpRaw, afterUp := rig.mustGet(t, "models", "glm")
	if len(afterUp.Spec.Layers) == 0 || afterUp.Spec.Layers[len(afterUp.Spec.Layers)-1].Name != "external-override" {
		t.Fatalf("upgrade did not preserve external-override last: %+v", afterUp.Spec.Layers)
	}
	if afterUpRaw.GetAnnotations()[extKey] != extVal {
		t.Fatalf("upgrade dropped extension annotation: %v", afterUpRaw.GetAnnotations())
	}
	foundEdit := false
	for _, l := range afterUp.Spec.Layers {
		if l.Name == "edit" {
			foundEdit = true
		}
	}
	if !foundEdit {
		t.Fatalf("upgrade did not apply Swiss edit layer: %+v", afterUp.Spec.Layers)
	}

	// Rollback also preserves the live non-Swiss layer and extension annotation while reverting Swiss layers.
	revDiffCode, revDiffBody := post(t, rig.srv, "/api/releases/models/glm/revisions/1/diff", map[string]any{})
	if revDiffCode != 200 {
		t.Fatalf("revision diff: %d %v", revDiffCode, revDiffBody)
	}
	rbCode, rbBody := post(t, rig.srv, "/api/releases/models/glm/rollback", map[string]any{
		"toRevision":     1,
		"expectRevision": asNum(revDiffBody["revision"]),
	})
	if rbCode != 200 {
		t.Fatalf("rollback: %d %v", rbCode, rbBody)
	}
	afterRBRaw, afterRB := rig.mustGet(t, "models", "glm")
	if len(afterRB.Spec.Layers) == 0 || afterRB.Spec.Layers[len(afterRB.Spec.Layers)-1].Name != "external-override" {
		t.Fatalf("rollback did not preserve external-override last: %+v", afterRB.Spec.Layers)
	}
	if afterRBRaw.GetAnnotations()[extKey] != extVal {
		t.Fatalf("rollback dropped extension annotation: %v", afterRBRaw.GetAnnotations())
	}
	for _, l := range afterRB.Spec.Layers {
		if l.Name == "edit" {
			t.Fatalf("rollback did not revert Swiss edit layer: %+v", afterRB.Spec.Layers)
		}
	}
}
