package server

import (
	"net/http/httptest"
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
	Kind        string           `json:"kind"`
	StoredForm  values.Tree      `json:"storedForm,omitempty"`
	Request     serviceIDRequest `json:"request"`
	Expect      serviceIDExpect  `json:"expect"`
}

type serviceIDRequest struct {
	Model         string      `json:"model,omitempty"`
	Release       string      `json:"release,omitempty"`
	ServiceID     string      `json:"serviceId,omitempty"`
	Overrides     values.Tree `json:"overrides,omitempty"`
	OverridesYAML string      `json:"overridesYAML,omitempty"`
	EditsYAML     string      `json:"editsYAML,omitempty"`
}

type serviceIDExpect struct {
	Status        int         `json:"status"`
	Release       string      `json:"release,omitempty"`
	Form          values.Tree `json:"form,omitempty"`
	FormAbsent    bool        `json:"formAbsent,omitempty"`
	NoServiceID   bool        `json:"noServiceId,omitempty"`
	ErrorContains string      `json:"errorContains,omitempty"`
}

func TestServiceIDCases(t *testing.T) {
	cases.Run(t, "testdata/service-id", func(t *testing.T, tc serviceIDCase) {
		runServiceIDCase(t, tc)
	})
}

func runServiceIDCase(t *testing.T, tc serviceIDCase) {
	t.Helper()
	var srv *httptest.Server
	switch tc.Kind {
	case "install":
		srv, _ = deployServer(t, true)
	case "upgrade":
		_, doc := livePlan(t, planRequest{
			Model: "qwen3.6-35b-a3b", Release: "r", Overrides: tc.StoredForm,
		})
		probe := liveProbe()
		probe.Rel = append(probe.Rel, cluster.Release{
			Name: "r", Namespace: "models", Status: "deployed", Revision: 3, SwissFiles: doc,
		})
		srv, _ = deployServerWith(t, probe, true)
	default:
		t.Fatalf("kind %q", tc.Kind)
	}

	body := map[string]any{}
	if tc.Kind == "upgrade" {
		body["fromRelease"] = "r"
	} else {
		body["model"] = tc.Request.Model
	}
	if tc.Request.Release != "" {
		body["release"] = tc.Request.Release
	}
	if tc.Request.ServiceID != "" {
		body["serviceId"] = tc.Request.ServiceID
	}
	if len(tc.Request.Overrides) > 0 {
		body["overrides"] = tc.Request.Overrides
	}
	if tc.Request.OverridesYAML != "" {
		body["overridesYAML"] = tc.Request.OverridesYAML
	}
	if tc.Request.EditsYAML != "" {
		body["editsYAML"] = tc.Request.EditsYAML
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
	form := layerDoc(out, "form")
	if tc.Expect.FormAbsent && form != nil {
		t.Fatalf("form layer %v, want none", form)
	}
	if tc.Expect.NoServiceID && form != nil {
		if _, ok := form["serviceId"]; ok {
			t.Fatalf("form has serviceId: %v", form)
		}
	}
	if tc.Expect.Form != nil && !reflect.DeepEqual(values.Tree(form), tc.Expect.Form) {
		t.Fatalf("form %v, want %v", form, tc.Expect.Form)
	}
}
