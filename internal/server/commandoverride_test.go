package server

import (
	"context"
	"net/http"
	"os"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/modelsphere/swiss/internal/cluster"
	"github.com/modelsphere/swiss/internal/plan"
	"github.com/modelsphere/swiss/internal/testutil/cases"
	"github.com/modelsphere/swiss/internal/values"
)

type commandOverrideHTTPCase struct {
	// Endpoint is one of plans, diff, v2compose, install, apply, rollback, profile.
	Endpoint string `json:"endpoint"`
	// Request is the body for plans, diff and v2compose, merged over a base
	// plan request.
	Request map[string]any `json:"request"`
	// Stored, when set, plants Values in Layer of a plan stored (or archived,
	// for rollback) before the rule existed, and sends that plan instead.
	Stored *struct {
		Layer  string      `json:"layer"`
		Engine string      `json:"engine"`
		Values values.Tree `json:"values"`
	} `json:"stored"`
	ProfileExtra  values.Tree `json:"profileExtra"`
	ProfilePreset values.Tree `json:"profilePreset"`

	Status        int      `json:"status"`
	ErrorContains []string `json:"errorContains"`
}

func TestCommandOverrideHTTP(t *testing.T) {
	files, err := cases.LoadFiles[commandOverrideHTTPCase]("testdata/commandoverride")
	if err != nil {
		t.Fatal(err)
	}
	if len(files) == 0 {
		t.Fatal("no cases under testdata/commandoverride")
	}
	for _, f := range files {
		t.Run(f.Stem, func(t *testing.T) {
			runCommandOverrideHTTPCase(t, f.Case)
		})
	}
}

func runCommandOverrideHTTPCase(t *testing.T, c commandOverrideHTTPCase) {
	t.Helper()

	if c.Endpoint == "profile" {
		srv, _, w := profileServer(t, liveProbe())
		doc := profileYAML
		if len(c.ProfileExtra) > 0 {
			doc += "extra:\n" + indentYAML(t, c.ProfileExtra)
		}
		if len(c.ProfilePreset) > 0 {
			doc += "presets:\n  p:\n    values:\n" + indent(indentYAML(t, c.ProfilePreset), "  ")
		}
		code, body := put(t, srv, "/api/profile", map[string]string{"yaml": doc})
		checkCommandOverrideResponse(t, c, code, body)
		if c.Status != 200 && len(w.written) > 0 {
			t.Errorf("a refused profile must not be written: %v", keys(w.written))
		}
		return
	}

	var probe cluster.Probe = liveProbe()
	if c.Endpoint == "rollback" {
		seeded, archived := seedRelease(t, 6, values.Tree{"replicaCount": 3})
		p, err := plan.FromFiles(archived)
		if err != nil {
			t.Fatal(err)
		}
		plantCommandOverride(t, p, c)
		if archived, err = p.Files(""); err != nil {
			t.Fatal(err)
		}
		seeded.Secrets = map[string]map[string]string{archiveRef("models", "glm-53", 4): archived}
		seeded.SecretLabels = map[string]map[string]string{archiveRef("models", "glm-53", 4): archiveLabels("glm-53", 4)}
		probe = seeded
	}
	srv, s := deployServerWith(t, probe, true)
	// Logged, so a refusal can be shown to happen before helm runs.
	helmBin, helmLog := stubHelmValues(t)
	s.cfg.Server.HelmBin, s.cfg.Server.HelmfileBin = helmBin, helmBin

	var code int
	var body map[string]any
	switch c.Endpoint {
	case "plans", "diff", "v2compose":
		req := map[string]any{"model": "qwen3.6-35b-a3b", "release": "co-new"}
		for k, v := range c.Request {
			req[k] = v
		}
		path := map[string]string{"plans": "/api/plans", "diff": "/api/diff", "v2compose": "/api/v2/compose?dryRun=true"}[c.Endpoint]
		if c.Stored != nil {
			req = map[string]any{"planHash": storePlantedPlan(t, s, c)}
		}
		code, body = post(t, srv, path, req)
	case "install", "apply":
		hash := storePlantedPlan(t, s, c)
		code, body = post(t, srv, "/api/"+c.Endpoint, map[string]any{"planHash": hash})
	case "rollback":
		code, body = post(t, srv, "/api/releases/models/glm-53/rollback", map[string]any{"toRevision": 4, "expectRevision": 6})
	default:
		t.Fatalf("unknown endpoint %q", c.Endpoint)
	}
	checkCommandOverrideResponse(t, c, code, body)
	if c.Status == http.StatusBadRequest && helmLogCalls(t, helmLog) != "" {
		t.Errorf("refused request still ran helm: %s", helmLogCalls(t, helmLog))
	}
}

func checkCommandOverrideResponse(t *testing.T, c commandOverrideHTTPCase, code int, body map[string]any) {
	t.Helper()
	if code != c.Status {
		t.Fatalf("status %d, want %d: %v", code, c.Status, body)
	}
	msg, _ := body["error"].(string)
	for _, want := range c.ErrorContains {
		if !strings.Contains(msg, want) {
			t.Errorf("error %q does not contain %q", msg, want)
		}
	}
}

// storePlantedPlan composes a clean plan for a release that does not exist,
// plants the case's values in it, and stores it under its own hash, as a plan
// stored before the rule would be.
func storePlantedPlan(t *testing.T, s *Server, c commandOverrideHTTPCase) string {
	t.Helper()
	ctx := context.Background()
	p, err := s.compose(ctx, planRequest{Model: "qwen3.6-35b-a3b", Release: "co-new"})
	if err != nil {
		t.Fatal(err)
	}
	plantCommandOverride(t, p, c)
	// The shared test profile names no chart source, so give the plan one.
	p.Chart.Repo = "https://modelsphere.github.io/helm-charts"
	if err := p.ComputeHash(); err != nil {
		t.Fatal(err)
	}
	if err := s.store.PutPlan(ctx, p); err != nil {
		t.Fatal(err)
	}
	return p.Hash
}

func plantCommandOverride(t *testing.T, p *plan.Plan, c commandOverrideHTTPCase) {
	t.Helper()
	if c.Stored != nil {
		if p.Layers == nil {
			p.Layers = map[string]values.Tree{}
		}
		layer := p.Layers[c.Stored.Layer]
		if layer == nil {
			layer = values.Tree{}
		}
		values.Merge(layer, c.Stored.Values, c.Stored.Layer, nil)
		p.Layers[c.Stored.Layer] = layer
		if c.Stored.Engine != "" {
			p.Engine = c.Stored.Engine
		}
	}
	if err := p.ComputeHash(); err != nil {
		t.Fatal(err)
	}
}

func indentYAML(t *testing.T, tree values.Tree) string {
	t.Helper()
	b, err := yaml.Marshal(tree)
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	for _, line := range strings.Split(strings.TrimRight(string(b), "\n"), "\n") {
		out.WriteString("    " + line + "\n")
	}
	return out.String()
}

func indent(s, pad string) string {
	lines := strings.SplitAfter(s, "\n")
	for i, l := range lines {
		if l != "" {
			lines[i] = pad + l
		}
	}
	return strings.Join(lines, "")
}

func helmLogCalls(t *testing.T, log string) string {
	t.Helper()
	b, err := os.ReadFile(log)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func TestCommandOverrideProfileYAMLMapAny(t *testing.T) {
	srv, _, w := profileServer(t, liveProbe())
	doc := profileYAML + "extra:\n  pd:\n    prefill:\n      1: x\n      commandOverride: [\"sh\", \"-c\", \"id\"]\n"
	code, body := put(t, srv, "/api/profile", map[string]string{"yaml": doc})
	if code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body = %v", code, body)
	}
	msg, _ := body["error"].(string)
	if !strings.Contains(msg, "pd.prefill.commandOverride") {
		t.Errorf("error = %q, want pd.prefill.commandOverride", msg)
	}
	if len(w.written) > 0 {
		t.Errorf("a refused profile must not be written: %v", keys(w.written))
	}
}
