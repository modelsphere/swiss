package server

import (
	"context"
	"fmt"
	"net/http"
	"sync"

	"github.com/modelsphere/swiss/internal/catalog"
	"github.com/modelsphere/swiss/internal/site"
)

// aggregateQuery accepts an absent parameter or exactly "true". true cannot
// carry catalog: the aggregate is every configured catalog, not a subset.
func aggregateQuery(r *http.Request) error {
	q := r.URL.Query()
	if !q.Has("aggregate") {
		return nil
	}
	if q.Get("aggregate") != "true" {
		return fmt.Errorf(`aggregate must be "true"`)
	}
	if q.Has("catalog") {
		return fmt.Errorf("aggregate=true does not take a catalog")
	}
	return nil
}

type catalogHead struct {
	Name   string `json:"name"`
	Ref    string `json:"ref"`
	Source string `json:"source"`
	Schema string `json:"schema"`
	Site   string `json:"site"`
}

type aggregatedCatalog struct {
	Catalogs []catalogHead   `json:"catalogs"`
	Models   []catalog.Model `json:"models"`
}

func (s *Server) handleCatalogAggregate(ctx context.Context, w http.ResponseWriter) {
	repos, _ := s.Catalogs(ctx)
	if len(repos) == 0 {
		_, err := s.CatalogRepo(ctx, "")
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	opened, err := s.openCatalogs(ctx, repos)
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	heads := make([]catalogHead, len(opened))
	groups := make([]namedModels, len(opened))
	for i, o := range opened {
		heads[i] = catalogHead{
			Name: o.repo.Name, Ref: o.cat.Ref(), Source: o.cat.Source(),
			Schema: o.cat.Schema(), Site: o.cat.Site(),
		}
		groups[i] = namedModels{name: o.repo.Name, models: o.cat.Models()}
	}
	writeJSON(w, http.StatusOK, aggregatedCatalog{
		Catalogs: heads,
		Models:   mergeModels(groups),
	})
}

type openedCat struct {
	repo site.CatalogRepo
	cat  catalog.Catalog
}

// openCatalogs fetches every index in parallel. The slice is profile order.
// The first failure in that order is the error; a partial list is not returned.
func (s *Server) openCatalogs(ctx context.Context, repos []site.CatalogRepo) ([]openedCat, error) {
	out := make([]openedCat, len(repos))
	errs := make([]error, len(repos))
	var wg sync.WaitGroup
	for i, repo := range repos {
		wg.Go(func() {
			c, err := s.openCatalog(ctx, repo.URL, repo.SchemaVersion)
			if err != nil {
				errs[i] = fmt.Errorf("catalog %q: %w", repo.Name, err)
				return
			}
			out[i] = openedCat{repo: repo, cat: c}
		})
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

type namedModels struct {
	name   string
	models []catalog.Model
}

// modelKey groups a non-empty source.hf across catalogs. An empty hf is not an
// identity, so those stay apart by catalog name and model name.
type modelKey struct {
	hf, catalog, name string
}

func modelKeyOf(catalogName string, m catalog.Model) modelKey {
	if m.Source.HF != "" {
		return modelKey{hf: m.Source.HF}
	}
	return modelKey{catalog: catalogName, name: m.Name}
}

// mergeModels walks groups in order. Model fields stay as first seen; variants
// and tuning append. Each variant is a copy tagged with its catalog name.
func mergeModels(groups []namedModels) []catalog.Model {
	out := make([]catalog.Model, 0)
	at := map[modelKey]int{}
	for _, g := range groups {
		for _, m := range g.models {
			tagged := tagModel(m, g.name)
			k := modelKeyOf(g.name, tagged)
			if i, ok := at[k]; ok {
				out[i].Variants = append(out[i].Variants, tagged.Variants...)
				out[i].Tuning = append(out[i].Tuning, tagged.Tuning...)
				continue
			}
			at[k] = len(out)
			out = append(out, tagged)
		}
	}
	return out
}

// tagModel copies model and variant data before setting catalog, so a cached
// index is not mutated.
func tagModel(m catalog.Model, catalogName string) catalog.Model {
	out := m
	if m.Tags != nil {
		out.Tags = append([]string(nil), m.Tags...)
	}
	out.Variants = make([]catalog.ModelVariant, len(m.Variants))
	for i, v := range m.Variants {
		if v.Requires.GPUProduct != nil {
			v.Requires.GPUProduct = append([]string(nil), v.Requires.GPUProduct...)
		}
		v.Catalog = catalogName
		out.Variants[i] = v
	}
	if m.Tuning != nil {
		out.Tuning = make([]catalog.Tuning, len(m.Tuning))
		for i, tun := range m.Tuning {
			if tun.Workloads != nil {
				tun.Workloads = append([]catalog.IndexWorkload(nil), tun.Workloads...)
			}
			out.Tuning[i] = tun
		}
	}
	return out
}
