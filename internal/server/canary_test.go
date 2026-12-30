package server

import (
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

func assertNoCanaryFields(t *testing.T, path string, body map[string]any) {
	t.Helper()
	for _, key := range []string{"canaryState", "managedBy", "assignedTo"} {
		if _, exists := body[key]; exists {
			t.Fatalf("%s unexpectedly exposed %s: %v", path, key, body)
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

func TestLLMMetadataPassthroughWithoutCanaryFields(t *testing.T) {
	rig := startRig(t, llmProbe(), true, false, backendLLMSVC)
	u := thirdPartyOwnedService()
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
		assertNoCanaryFields(t, path, body)
		if body["uid"] != "child-uid" {
			t.Fatalf("%s missing uid: %v", path, body)
		}
		labels, _ := body["labels"].(map[string]any)
		if labels[testExternalPrefix+"owner-name"] != "demo" || labels[testExternalPrefix+"owner-uid"] != "parent-uid" {
			t.Fatalf("%s unexpected labels: %v", path, body)
		}
		gotAnns, _ := body["annotations"].(map[string]any)
		if gotAnns[testExternalAssignment] != `{"name":"demo","role":"arm"}` {
			t.Fatalf("%s unexpected annotations: %v", path, body)
		}
		owners, _ := body["ownerReferences"].([]any)
		if len(owners) != 1 {
			t.Fatalf("%s unexpected ownerReferences: %v", path, body)
		}
		ref, _ := owners[0].(map[string]any)
		if ref["kind"] != "Experiment" || ref["name"] != "demo" || ref["uid"] != "parent-uid" || ref["controller"] != true {
			t.Fatalf("%s unexpected ownerReference entry: %v", path, ref)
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

func TestMetadataPassthroughFollowsLiveUpdates(t *testing.T) {
	rig := startRig(t, llmProbe(), true, false, backendLLMSVC)
	u := thirdPartyOwnedService()
	u.SetLabels(nil)
	u.SetOwnerReferences(nil)
	live, err := rig.c.Create(t.Context(), u)
	if err != nil {
		t.Fatal(err)
	}
	controller := true
	for _, step := range []struct {
		wantAnn   bool
		wantLabel bool
		wantOwner bool
	}{
		{false, false, false},
		{true, false, false},
		{true, true, true},
		{true, false, false},
		{false, false, false},
	} {
		if step.wantLabel {
			live.SetLabels(map[string]string{testExternalPrefix + "owner-name": "demo"})
		} else {
			live.SetLabels(nil)
		}
		if step.wantOwner {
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
		if step.wantAnn {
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
			assertNoCanaryFields(t, path, body)
			labels, _ := body["labels"].(map[string]any)
			if (labels[testExternalPrefix+"owner-name"] == "demo") != step.wantLabel {
				t.Fatalf("%s labels mismatch (wantLabel=%v): %v", path, step.wantLabel, body)
			}
			gotAnns, _ := body["annotations"].(map[string]any)
			if (gotAnns[testExternalAssignment] == "active") != step.wantAnn {
				t.Fatalf("%s annotations mismatch (wantAnn=%v): %v", path, step.wantAnn, body)
			}
			owners, _ := body["ownerReferences"].([]any)
			if (len(owners) == 1) != step.wantOwner {
				t.Fatalf("%s ownerReferences mismatch (wantOwner=%v): %v", path, step.wantOwner, body)
			}
		}
	}
}

func TestUpgradeAndRollbackCarryForwardThirdPartyLayers(t *testing.T) {
	rig := startRig(t, llmProbe(), true, true, backendLLMSVC)
	// Initial deploy of a standard catalog release.
	hash1 := rig.storePlan(t, map[string]any{"release": "glm"})
	code, body := post(t, rig.srv, "/api/install", map[string]any{"planHash": hash1})
	if code != 200 {
		t.Fatalf("install: %d %v", code, body)
	}

	// Simulate an external controller (or release-0.7 arm) appending a non-Swiss
	// layer onto the live LLMService.
	live, err := rig.c.Get(t.Context(), "models", "glm")
	if err != nil {
		t.Fatal(err)
	}
	obj, err := llmsvc.FromUnstructured(live)
	if err != nil {
		t.Fatal(err)
	}
	obj.Spec.Layers = append(obj.Spec.Layers, llmsvc.Layer{
		Name:   "canary-system",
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

	// Normal upgrade must carry forward the non-Swiss layer.
	upCode, upBody := post(t, rig.srv, "/api/plans", map[string]any{
		"fromRelease": "glm",
		"namespace":   "models",
		"editsYAML":   "extraArgs:\n  - --keep-me\n",
	})
	if upCode != 200 {
		t.Fatalf("upgrade plan: %d %v", upCode, upBody)
	}
	upLayers, _ := upBody["layers"].(map[string]any)
	if _, ok := upLayers["canary-system"]; !ok {
		t.Fatalf("upgrade dropped non-Swiss layer: %v", upBody)
	}
	upOrder, _ := upBody["layerOrder"].([]any)
	if len(upOrder) == 0 || upOrder[len(upOrder)-1] != "canary-system" {
		t.Fatalf("expected non-Swiss layer last in layerOrder, got %v", upOrder)
	}

	// Rollback overlay must also carry forward the live non-Swiss layer onto an
	// archived plan that predated it.
	archPlan, err := rig.s.store.Plan(t.Context(), hash1)
	if err != nil {
		t.Fatal(err)
	}
	archClone := clonePlan(archPlan)
	if err := rig.s.overlayAutoscale(t.Context(), "models", "glm", archClone); err != nil {
		t.Fatalf("overlayAutoscale: %v", err)
	}
	if _, ok := archClone.Layers["canary-system"]; !ok {
		t.Fatalf("rollback overlay dropped live non-Swiss layer: %+v", archClone.Layers)
	}
	if got := archClone.OrderedLayers(); len(got) == 0 || got[len(got)-1] != "canary-system" {
		t.Fatalf("rollback overlay layer order = %v", got)
	}
}
