package server

import (
	"strings"
	"testing"

	"github.com/modelsphere/swiss/internal/llmsvc"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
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

func assertOnlySwissMetadata(t *testing.T, path string, body map[string]any) {
	t.Helper()
	for _, key := range []string{"canaryState", "managedBy", "assignedTo", "ownerReferences"} {
		if _, exists := body[key]; exists {
			t.Fatalf("%s unexpectedly exposed %s: %v", path, key, body)
		}
	}
	for _, field := range []string{"labels", "annotations"} {
		m, ok := body[field].(map[string]any)
		if !ok {
			continue
		}
		for k := range m {
			if !strings.HasPrefix(k, llmsvc.SwissAnnotationPrefix) {
				t.Fatalf("%s unexpectedly exposed non-swiss %s key %q: %v", path, field, k, body)
			}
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

func TestLLMSwissMetadataOnlyOnDeploymentsAndStatus(t *testing.T) {
	rig := startRig(t, llmProbe(), true, false, backendLLMSVC)
	u := thirdPartyOwnedService()
	labels := u.GetLabels()
	labels[llmsvc.SwissAnnotationPrefix+"phase"] = "applied"
	u.SetLabels(labels)
	anns := u.GetAnnotations()
	anns[testExternalAssignment] = `{"name":"demo","role":"arm"}`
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
		assertOnlySwissMetadata(t, path, body)
		if body["uid"] != "child-uid" {
			t.Fatalf("%s missing uid: %v", path, body)
		}
		gotLabels, _ := body["labels"].(map[string]any)
		if gotLabels[llmsvc.SwissAnnotationPrefix+"phase"] != "applied" || len(gotLabels) != 1 {
			t.Fatalf("%s unexpected labels: %v", path, body)
		}
		gotAnns, _ := body["annotations"].(map[string]any)
		if gotAnns[llmsvc.AnnProfile] != "prod" || len(gotAnns) != 1 {
			t.Fatalf("%s unexpected annotations: %v", path, body)
		}
	}
}

func TestThirdPartyMetadataKeepsNormalServiceOperations(t *testing.T) {
	for _, kind := range []string{"owned", "annotated", "malformed", "labeled"} {
		for _, operation := range []string{"apply", "install", "rollback", "uninstall", "slo read", "slo write", "slo reset"} {
			t.Run(kind+"/"+operation, func(t *testing.T) {
				statuses := make([]int, 0, 2)
				for _, marked := range []bool{false, true} {
					var sent map[string]any
					up := sloStub(t, true, true, &sent)
					probe := llmProbe()
					probe.Maps["swiss/site-profile"] = map[string]string{"profile.yaml": probe.Maps["swiss/site-profile"]["profile.yaml"] + "\nscaler:\n  sloAddress: " + up.URL + "\n  sloTokenSecret: llm-scaler/slo-api\n"}
					probe.Secrets["llm-scaler/slo-api"] = map[string]string{"token": "slo-secret"}
					rig := startRig(t, probe, true, true, backendLLMSVC)
					u := thirdPartyOwnedService()
					u.SetName("glm")
					if !marked || kind != "owned" {
						u.SetOwnerReferences(nil)
						u.SetLabels(nil)
					}
					if marked {
						switch kind {
						case "annotated":
							anns := u.GetAnnotations()
							anns[testExternalAssignment] = `{"name":"demo","role":"arm"}`
							u.SetAnnotations(anns)
						case "malformed":
							anns := u.GetAnnotations()
							anns[testExternalAssignment] = "{broken"
							u.SetAnnotations(anns)
						case "labeled":
							u.SetLabels(map[string]string{testExternalPrefix + "owner-name": "demo"})
						}
					}
					if _, err := rig.c.Create(t.Context(), u); err != nil {
						t.Fatal(err)
					}
					hash := rig.storePlan(t, map[string]any{"release": "glm"})
					var code int
					var body map[string]any
					switch operation {
					case "apply":
						code, body = post(t, rig.srv, "/api/apply", map[string]any{"planHash": hash, "expectRevision": 1})
					case "install":
						code, body = post(t, rig.srv, "/api/install", map[string]any{"planHash": hash})
					case "rollback":
						code, body = post(t, rig.srv, "/api/releases/models/glm/rollback", map[string]any{"toRevision": 1, "expectRevision": 1})
					case "uninstall":
						code, body = del(t, rig.srv, "/api/releases/models/glm")
					case "slo read":
						code, body = get(t, rig.srv, "/api/releases/models/glm/slo")
					case "slo write":
						code, body = put(t, rig.srv, "/api/releases/models/glm/slo", map[string]any{"priority": 10})
					case "slo reset":
						code, body = del(t, rig.srv, "/api/releases/models/glm/slo")
					}
					if operation == "apply" || operation == "uninstall" || operation == "slo read" || operation == "slo write" || operation == "slo reset" {
						if code < 200 || code >= 300 {
							t.Fatalf("marked=%v: %d %v", marked, code, body)
						}
					}
					statuses = append(statuses, code)
				}
				if statuses[0] != statuses[1] {
					t.Fatalf("ordinary=%d marked=%d", statuses[0], statuses[1])
				}
			})
		}
	}
}

func TestSwissMetadataFollowsLiveUpdates(t *testing.T) {
	rig := startRig(t, llmProbe(), true, false, backendLLMSVC)
	u := thirdPartyOwnedService()
	u.SetLabels(nil)
	u.SetOwnerReferences(nil)
	live, err := rig.c.Create(t.Context(), u)
	if err != nil {
		t.Fatal(err)
	}
	controller := true
	swissLabel := llmsvc.SwissAnnotationPrefix + "phase"
	swissAnn := llmsvc.SwissAnnotationPrefix + "note"
	for _, step := range []struct {
		wantSwissLabel bool
		wantSwissAnn   bool
		setExternal    bool
	}{
		{false, false, false},
		{true, false, true},
		{true, true, true},
		{false, true, true},
		{false, false, false},
	} {
		labels := map[string]string{}
		if step.wantSwissLabel {
			labels[swissLabel] = "applied"
		}
		if step.setExternal {
			labels[testExternalPrefix+"owner-name"] = "demo"
		}
		if len(labels) == 0 {
			labels = nil
		}
		live.SetLabels(labels)
		if step.setExternal {
			live.SetOwnerReferences([]metav1.OwnerReference{{
				APIVersion: testExternalPrefix + "v1alpha1",
				Kind:       "Experiment",
				Name:       "demo",
				UID:        "parent-uid",
				Controller: &controller,
			}})
		} else {
			live.SetOwnerReferences(nil)
		}
		anns := live.GetAnnotations()
		if step.wantSwissAnn {
			anns[swissAnn] = "updated"
		} else {
			delete(anns, swissAnn)
		}
		if step.setExternal {
			anns[testExternalAssignment] = "active"
		} else {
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
			assertOnlySwissMetadata(t, path, body)
			gotLabels, _ := body["labels"].(map[string]any)
			if (gotLabels[swissLabel] == "applied") != step.wantSwissLabel {
				t.Fatalf("%s labels mismatch (wantSwissLabel=%v): %v", path, step.wantSwissLabel, body)
			}
			gotAnns, _ := body["annotations"].(map[string]any)
			if (gotAnns[swissAnn] == "updated") != step.wantSwissAnn {
				t.Fatalf("%s annotations mismatch (wantSwissAnn=%v): %v", path, step.wantSwissAnn, body)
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

	// Simulate an external controller appending a non-Swiss layer onto the live LLMService.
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

	// Applying the upgrade preserves the live non-Swiss layer at the write boundary.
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
	_, afterUp := rig.mustGet(t, "models", "glm")
	if len(afterUp.Spec.Layers) == 0 || afterUp.Spec.Layers[len(afterUp.Spec.Layers)-1].Name != "external-override" {
		t.Fatalf("upgrade did not preserve external-override last: %+v", afterUp.Spec.Layers)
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

	// Rollback also preserves the live non-Swiss layer while reverting Swiss layers.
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
	_, afterRB := rig.mustGet(t, "models", "glm")
	if len(afterRB.Spec.Layers) == 0 || afterRB.Spec.Layers[len(afterRB.Spec.Layers)-1].Name != "external-override" {
		t.Fatalf("rollback did not preserve external-override last: %+v", afterRB.Spec.Layers)
	}
	for _, l := range afterRB.Spec.Layers {
		if l.Name == "edit" {
			t.Fatalf("rollback did not revert Swiss edit layer: %+v", afterRB.Spec.Layers)
		}
	}
}
