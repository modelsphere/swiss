package server

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/modelsphere/swiss/internal/cluster"
	"github.com/modelsphere/swiss/internal/gpu"
	"github.com/modelsphere/swiss/internal/plan"
	"github.com/modelsphere/swiss/internal/values"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
)

func (s *Server) modelPreflight(ctx context.Context, modelLabel string, gpus gpu.Table, resource string, products []string, matchGPU bool, required int) string {
	k, ok := s.probe.(*cluster.Kube)
	if !ok || k.Clientset() == nil {
		return ""
	}
	nodes, err := k.Clientset().CoreV1().Nodes().List(ctx, metav1.ListOptions{LabelSelector: labels.Set{modelLabel: "ready"}.String()})
	if err != nil {
		return fmt.Sprintf("model availability preflight could not list nodes for %s=ready: %v", modelLabel, err)
	}
	spec, _ := gpus.Lookup(resource)
	var productValues []string
	if matchGPU && spec.LabelKey != "" {
		for _, product := range products {
			productValues = append(productValues, spec.Values(product)...)
		}
	}
	count := 0
	for _, node := range nodes.Items {
		if node.Spec.Unschedulable || node.Labels[modelLabel] != "ready" {
			continue
		}
		if len(productValues) > 0 && !slices.Contains(productValues, node.Labels[spec.LabelKey]) {
			continue
		}
		for _, condition := range node.Status.Conditions {
			if condition.Type == corev1.NodeReady && condition.Status == corev1.ConditionTrue {
				count++
				break
			}
		}
	}
	if count < required {
		return fmt.Sprintf("model availability preflight: %d Ready schedulable nodes with %s=ready matching GPU products; deployment requires at least %d", count, modelLabel, required)
	}
	return ""
}

func withoutModelPlacement(form values.Tree, placement *plan.ModelPlacement) (values.Tree, error) {
	if placement == nil || form == nil {
		return form, nil
	}
	raw, err := json.Marshal(form)
	if err != nil {
		return nil, err
	}
	var clean values.Tree
	if err := json.Unmarshal(raw, &clean); err != nil {
		return nil, err
	}
	nodeValue, _ := values.Get(clean, "affinity.nodeAffinity")
	node, ok := nodeValue.(map[string]any)
	if !ok {
		return clean, nil
	}
	matches := func(v any) bool {
		expr, ok := v.(map[string]any)
		if !ok || expr["key"] != placement.LabelKey || expr["operator"] != "In" {
			return false
		}
		vals, _ := expr["values"].([]any)
		return len(vals) == 1 && vals[0] == "ready"
	}
	if placement.Mode == "required" {
		required, _ := node["requiredDuringSchedulingIgnoredDuringExecution"].(map[string]any)
		terms, _ := required["nodeSelectorTerms"].([]any)
		var kept []any
		for _, v := range terms {
			term, ok := v.(map[string]any)
			if !ok {
				kept = append(kept, v)
				continue
			}
			exprs, _ := term["matchExpressions"].([]any)
			keptExprs := slices.DeleteFunc(exprs, matches)
			if len(keptExprs) == len(exprs) {
				kept = append(kept, term)
				continue
			}
			if len(keptExprs) == 0 {
				delete(term, "matchExpressions")
			} else {
				term["matchExpressions"] = keptExprs
			}
			fields, _ := term["matchFields"].([]any)
			if len(keptExprs) > 0 || len(fields) > 0 {
				kept = append(kept, term)
			}
		}
		if len(kept) == 0 {
			delete(node, "requiredDuringSchedulingIgnoredDuringExecution")
		} else {
			required["nodeSelectorTerms"] = kept
		}
	}
	if placement.Mode == "preferred" {
		preferred, _ := node["preferredDuringSchedulingIgnoredDuringExecution"].([]any)
		removed := false
		kept := slices.DeleteFunc(preferred, func(v any) bool {
			if removed {
				return false
			}
			rule, ok := v.(map[string]any)
			if !ok || rule["weight"] != float64(100) {
				return false
			}
			term, _ := rule["preference"].(map[string]any)
			exprs, _ := term["matchExpressions"].([]any)
			if len(term) == 1 && len(exprs) == 1 && matches(exprs[0]) {
				removed = true
				return true
			}
			return false
		})
		if len(kept) == 0 {
			delete(node, "preferredDuringSchedulingIgnoredDuringExecution")
		} else {
			node["preferredDuringSchedulingIgnoredDuringExecution"] = kept
		}
	}
	if len(node) == 0 {
		affinity, _ := clean["affinity"].(map[string]any)
		delete(affinity, "nodeAffinity")
		if len(affinity) == 0 {
			delete(clean, "affinity")
		}
	}
	return clean, nil
}
