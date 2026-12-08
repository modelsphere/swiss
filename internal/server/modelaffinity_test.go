package server

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/modelsphere/swiss/internal/cluster"
	"github.com/modelsphere/swiss/internal/gpu"
	"github.com/modelsphere/swiss/internal/modelkey"
	"github.com/modelsphere/swiss/internal/plan"
	"github.com/modelsphere/swiss/internal/values"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientfake "k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
)

func TestModelAffinityPlan(t *testing.T) {
	const required = "affinity.nodeAffinity.requiredDuringSchedulingIgnoredDuringExecution.nodeSelectorTerms"
	const preferred = "affinity.nodeAffinity.preferredDuringSchedulingIgnoredDuringExecution"
	for _, tc := range []struct {
		name, profileMode, requestMode, localPath, overridePath, wantPath, wantKey string
		roots                                                                      []string
	}{
		{name: "legacy"},
		{name: "off overrides required", profileMode: "required", requestMode: "off"},
		{name: "required inherits", profileMode: "required", wantPath: required, wantKey: "Qwen3.6-35B-A3B"},
		{name: "preferred request", requestMode: "preferred", wantPath: preferred, wantKey: "Qwen3.6-35B-A3B"},
		{name: "request path first", requestMode: "required", localPath: "/mnt/disk0/models/picked", overridePath: "/mnt/disk0/models/ignored", wantPath: required, wantKey: "picked"},
		{name: "override path", requestMode: "required", overridePath: "/mnt/disk0/models/override", wantPath: required, wantKey: "override"},
		{name: "explicit roots longest", requestMode: "required", localPath: "/other/nested/picked", roots: []string{"/other", "/other/nested"}, wantPath: required, wantKey: "picked"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := New(testConfig("prod-b300"), fakeProbe(), discardLogger(), "test")
			prof, err := s.Profile(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			prof.Model.Affinity, prof.Model.RootDirs = tc.profileMode, tc.roots
			prof.Model.LabelPrefix = "weights.example.com"
			req := planRequest{Model: "qwen3.6-35b-a3b", ModelAffinity: tc.requestMode, LocalPath: tc.localPath}
			if tc.overridePath != "" {
				req.Overrides = values.Tree{"model": values.Tree{"localPath": tc.overridePath}}
			}
			p, err := s.compose(t.Context(), req)
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantPath == "" {
				raw, _ := values.Get(p.Values(), required)
				if strings.Contains(stringMustJSON(t, raw), "weights.example.com") {
					t.Fatalf("unexpected affinity: %v", raw)
				}
				if _, set := values.Get(p.Values(), preferred); set {
					t.Fatal("unexpected preferred affinity")
				}
				return
			}
			rule, _ := values.Get(p.Values(), tc.wantPath)
			encoded := stringMustJSON(t, rule)
			if !strings.Contains(encoded, `"key":"weights.example.com/`+tc.wantKey+`"`) || !strings.Contains(encoded, `"values":["ready"]`) {
				t.Fatalf("wrong rule: %s", encoded)
			}
			if tc.wantPath == preferred && !strings.Contains(encoded, `"weight":100`) {
				t.Fatalf("wrong weight: %s", encoded)
			}
			if len(p.Warnings) != 0 {
				t.Fatalf("offline preflight must be skipped: %v", p.Warnings)
			}
		})
	}
}

func TestModelAffinityRejectsInvalidInput(t *testing.T) {
	for _, req := range []planRequest{
		{Model: "qwen3.6-35b-a3b", ModelAffinity: "typo"},
		{ReuseSource: true, ModelAffinity: "typo"},
		{Model: "qwen3.6-35b-a3b", ModelAffinity: "required", LocalPath: "/outside/model"},
		{Model: "qwen3.6-35b-a3b", ModelAffinity: "preferred", LocalPath: "/outside/model"},
		{Model: "qwen3.6-35b-a3b", ModelAffinity: "required", Overrides: values.Tree{"model": values.Tree{"localPath": 123}}},
	} {
		s := New(testConfig("prod-b300"), fakeProbe(), discardLogger(), "test")
		if _, err := s.compose(t.Context(), req); err == nil || !strings.Contains(strings.ToLower(err.Error()), "model") {
			t.Fatalf("req %+v: want clear model affinity error, got %v", req, err)
		}
	}
}

func TestModelPreflight(t *testing.T) {
	const modelLabel = "model.modelsphere.dev/qwen"
	table := gpu.Table{{Vendor: "nvidia", Resource: "nvidia.com/gpu", LabelKey: "nvidia.com/gpu.product", Products: []gpu.Product{{Product: "Canonical-H100", Values: []string{"H100"}}}}}
	node := func(name, state, product string, ready, cordoned bool) *corev1.Node {
		status := corev1.ConditionFalse
		if ready {
			status = corev1.ConditionTrue
		}
		return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{modelLabel: state, "nvidia.com/gpu.product": product}}, Spec: corev1.NodeSpec{Unschedulable: cordoned}, Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: status}}}}
	}
	nodes := []runtime.Object{
		node("ready", "ready", "H100", true, false),
		node("not-ready", "ready", "H100", false, false),
		node("cordoned", "ready", "H100", true, true),
		node("wrong-model", "copying", "H100", true, false),
		node("wrong-gpu", "ready", "A100", true, false),
	}
	for _, tc := range []struct {
		name     string
		required int
		matchGPU bool
		fail     bool
		want     string
	}{
		{name: "enough", required: 1, matchGPU: true},
		{name: "alias", required: 1, matchGPU: true},
		{name: "multinode", required: 2, matchGPU: true, want: "1 Ready schedulable nodes"},
		{name: "no GPU pin", required: 2},
		{name: "zero", required: 1, matchGPU: true, want: "0 Ready schedulable nodes"},
		{name: "list forbidden", required: 1, matchGPU: true, fail: true, want: "could not list nodes"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cs := clientfake.NewSimpleClientset(nodes...)
			if tc.fail {
				cs.PrependReactor("list", "nodes", func(clienttesting.Action) (bool, runtime.Object, error) { return true, nil, errors.New("forbidden") })
			}
			s := New(testConfig("prod-b300"), cluster.NewKubeWithClient(cs), discardLogger(), "test")
			products := []string{"H100"}
			if tc.name == "alias" {
				products = []string{"Canonical-H100"}
			}
			if tc.name == "zero" {
				products = []string{"H800"}
			}
			warning := s.modelPreflight(t.Context(), modelLabel, table, "nvidia.com/gpu", products, tc.matchGPU, tc.required)
			if tc.want == "" && warning != "" || tc.want != "" && !strings.Contains(warning, tc.want) {
				t.Fatalf("got %q, want %q", warning, tc.want)
			}
			actions := cs.Actions()
			if len(actions) != 1 || actions[0].GetVerb() != "list" {
				t.Fatalf("actions: %v", actions)
			}
			selector := actions[0].(clienttesting.ListAction).GetListRestrictions().Labels.String()
			if selector != modelLabel+"=ready" {
				t.Fatalf("selector = %s", selector)
			}
		})
	}
	s := New(testConfig("prod-b300"), cluster.NewKubeWithClient(nil), discardLogger(), "test")
	if warning := s.modelPreflight(context.Background(), modelLabel, table, "nvidia.com/gpu", nil, false, 1); warning != "" {
		t.Fatal(warning)
	}
}

func TestModelAffinityPreflightIsAttachedToPlan(t *testing.T) {
	cs := clientfake.NewSimpleClientset()
	s := New(testConfig("prod-b300"), cluster.NewKubeWithClient(cs), discardLogger(), "test")
	prof, err := New(testConfig("prod-b300"), fakeProbe(), discardLogger(), "test").Profile(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	s.profile, s.profileAt = prof, time.Now()
	p, err := s.compose(t.Context(), planRequest{Model: "qwen3.6-35b-a3b", ModelAffinity: "required"})
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Warnings) == 0 || !strings.Contains(strings.Join(p.Warnings, " "), "0 Ready schedulable nodes") {
		t.Fatalf("warnings: %v", p.Warnings)
	}
	rule, _ := values.Get(p.Values(), "affinity.nodeAffinity.requiredDuringSchedulingIgnoredDuringExecution.nodeSelectorTerms")
	if !strings.Contains(stringMustJSON(t, rule), modelkey.DefaultPrefix) {
		t.Fatalf("missing model rule: %v", rule)
	}
}

func stringMustJSON(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestModelAffinityModeCarriesToUpgrade(t *testing.T) {
	_, s, _, _ := twoCatalogs(t, "", func(a, _ string) []cluster.Release {
		return []cluster.Release{deployedFrom(catalogSource(a, "v1"), "public", "sha256:old")}
	})
	for _, mode := range []string{"", "off", "required", "preferred"} {
		for _, form := range []values.Tree{nil, {"replicaCount": 2}} {
			req, err := s.carryForward(t.Context(), planRequest{FromRelease: "r", Namespace: "ns", ModelAffinity: mode, Overrides: form})
			if err != nil {
				t.Fatal(err)
			}
			if req.ModelAffinity != mode {
				t.Errorf("mode %q with form %v: got %q", mode, form, req.ModelAffinity)
			}
		}
	}
}

func TestModelAffinityUpgradeReplacesGeneratedPlacement(t *testing.T) {
	const required = "affinity.nodeAffinity.requiredDuringSchedulingIgnoredDuringExecution.nodeSelectorTerms"
	const preferred = "affinity.nodeAffinity.preferredDuringSchedulingIgnoredDuringExecution"
	for _, oldMode := range []string{"required", "preferred"} {
		for _, nextMode := range []string{"off", oldMode} {
			for _, echoForm := range []bool{false, true} {
				t.Run(oldMode+"/"+nextMode+"/echo="+strconv.FormatBool(echoForm), func(t *testing.T) {
					form := values.Tree{}
					term := values.Tree{"matchExpressions": []any{inExpr("zone", []any{"a"})}}
					if oldMode == "required" {
						if err := values.Set(form, required, []any{term}); err != nil {
							t.Fatal(err)
						}
					} else {
						if err := values.Set(form, preferred, []any{values.Tree{"weight": 20, "preference": term}}); err != nil {
							t.Fatal(err)
						}
					}
					p, files := livePlan(t, planRequest{Model: "qwen3.6-35b-a3b", Release: "r", ModelAffinity: oldMode, LocalPath: "/mnt/disk0/models/old", Overrides: form})
					if p.ModelPlacement == nil {
						t.Fatal("missing placement ownership")
					}
					before := stringMustJSON(t, p)
					probe := fakeProbe()
					probe.Rel = []cluster.Release{{Name: "r", Namespace: "models", Status: "deployed", Revision: 1, SwissFiles: files}}
					s := New(testConfig("prod-b300"), probe, discardLogger(), "test")
					req := planRequest{FromRelease: "r", Namespace: "models", ModelAffinity: nextMode, LocalPath: "/mnt/disk0/models/new"}
					if echoForm {
						req.Overrides = p.Layers[values.LayerForm]
					}
					next, err := s.compose(t.Context(), req)
					if err != nil {
						t.Fatal(err)
					}
					rules := stringMustJSON(t, next.Values())
					if strings.Contains(rules, `model.modelsphere.dev/old`) {
						t.Fatalf("stale model rule: %s", rules)
					}
					if !strings.Contains(rules, `"key":"zone"`) {
						t.Fatalf("lost user rule: %s", rules)
					}
					if nextMode == "off" {
						if next.ModelPlacement != nil || strings.Contains(rules, `model.modelsphere.dev/new`) {
							t.Fatalf("off retained model placement: %s", rules)
						}
					} else {
						if strings.Count(rules, `model.modelsphere.dev/new`) != 1 {
							t.Fatalf("expected exactly one new model rule: %s", rules)
						}
					}
					if after := stringMustJSON(t, p); before != after {
						t.Fatal("upgrade modified the previous plan")
					}
				})
			}
		}
	}
}

func TestModelAffinityCleanupGeneratedOnlyTerm(t *testing.T) {
	form := values.Tree{"affinity": values.Tree{"nodeAffinity": values.Tree{"requiredDuringSchedulingIgnoredDuringExecution": values.Tree{"nodeSelectorTerms": []any{values.Tree{"matchExpressions": []any{inExpr("models.example.com/old", []any{"ready"})}, "matchFields": []any{}}}}}}}
	before := stringMustJSON(t, form)
	clean, err := withoutModelPlacement(form, &plan.ModelPlacement{Mode: "required", LabelKey: "models.example.com/old"})
	if err != nil {
		t.Fatal(err)
	}
	if len(clean) != 0 {
		t.Fatalf("generated-only rule should leave no empty affinity: %v", clean)
	}
	if before != stringMustJSON(t, form) {
		t.Fatal("cleanup modified the input")
	}
}
