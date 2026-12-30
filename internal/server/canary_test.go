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

func assertOnlyExtensionAnnotations(t *testing.T, path string, body map[string]any) {
	t.Helper()
	for _, key := range []string{"canaryState", "managedBy", "assignedTo", "ownerReferences", "labels"} {
		if _, exists := body[key]; exists {
			t.Fatalf("%s unexpectedly exposed %s: %v", path, key, body)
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
