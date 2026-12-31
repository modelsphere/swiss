package server

import (
	"reflect"
	"strings"
	"testing"

	"github.com/modelsphere/swiss/internal/cluster"
	"github.com/modelsphere/swiss/internal/testutil/cases"
	"github.com/modelsphere/swiss/internal/values"
)

type serviceIDCase struct {
	Name        string           `json:"name"`
	Description string           `json:"description,omitempty"`
	StoredForm  values.Tree      `json:"storedForm"`
	Request     serviceIDRequest `json:"request"`
	Expect      serviceIDExpect  `json:"expect"`
}

type serviceIDRequest struct {
	ServiceID string      `json:"serviceId,omitempty"`
	Overrides values.Tree `json:"overrides,omitempty"`
}

type serviceIDExpect struct {
	Status        int         `json:"status"`
	Release       string      `json:"release,omitempty"`
	Form          values.Tree `json:"form,omitempty"`
	ErrorContains string      `json:"errorContains,omitempty"`
}

func TestServiceIDCases(t *testing.T) {
	cases.Run(t, "testdata/service-id", func(t *testing.T, tc serviceIDCase) {
		runServiceIDCase(t, tc)
	})
}

func runServiceIDCase(t *testing.T, tc serviceIDCase) {
	t.Helper()
	_, doc := livePlan(t, planRequest{
		Model: "qwen3.6-35b-a3b", Release: "r", Overrides: tc.StoredForm,
	})
	probe := liveProbe()
	probe.Rel = append(probe.Rel, cluster.Release{
		Name: "r", Namespace: "models", Status: "deployed", Revision: 3, SwissFiles: doc,
	})
	srv, _ := deployServerWith(t, probe, true)

	body := map[string]any{"fromRelease": "r"}
	if tc.Request.ServiceID != "" {
		body["serviceId"] = tc.Request.ServiceID
	}
	if len(tc.Request.Overrides) > 0 {
		body["overrides"] = tc.Request.Overrides
	}
	code, out := post(t, srv, "/api/plans", body)
	if code != tc.Expect.Status {
		t.Fatalf("status %d, want %d: %v", code, tc.Expect.Status, out)
	}
	if want := tc.Expect.ErrorContains; want != "" && !strings.Contains(errText(out), want) {
		t.Fatalf("error %q, want it to contain %q", errText(out), want)
	}
	if tc.Expect.Release != "" {
		rel, _ := out["release"].(map[string]any)
		if rel["name"] != tc.Expect.Release {
			t.Fatalf("release %v, want %s", rel["name"], tc.Expect.Release)
		}
	}
	if tc.Expect.Form != nil && !reflect.DeepEqual(values.Tree(layerDoc(out, "form")), tc.Expect.Form) {
		t.Fatalf("form %v, want %v", layerDoc(out, "form"), tc.Expect.Form)
	}
}
