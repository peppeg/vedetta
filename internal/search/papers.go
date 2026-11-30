package search

import (
	"context"
	"log"
)

// PapersProvider is the search behind the Deep's search_papers tool:
// OpenAlex, every discipline, and Europe PMC, life sciences only but without a
// daily budget, when OpenAlex fails (its free budget, a network error) or
// finds nothing.
type PapersProvider struct {
	primary Provider
	backup  Provider
}

func NewPapersProvider(openAlexKey string) *PapersProvider {
	return &PapersProvider{primary: NewOpenAlexProvider(openAlexKey), backup: NewAcademicProvider()}
}

// NewPapersProviderWith is for tests and for other services.
func NewPapersProviderWith(primary, backup Provider) *PapersProvider {
	return &PapersProvider{primary: primary, backup: backup}
}

func (p *PapersProvider) Name() string { return "papers" }

func (p *PapersProvider) Search(ctx context.Context, query string, opts Options) ([]Result, error) {
	res, err := p.primary.Search(ctx, query, opts)
	if err == nil && len(res) > 0 {
		return res, nil
	}
	if p.backup == nil {
		return res, err
	}
	if err != nil {
		log.Printf("[papers] %s failed, asking %s: %v", p.primary.Name(), p.backup.Name(), err)
	}
	bres, berr := p.backup.Search(ctx, query, opts)
	if berr == nil && len(bres) > 0 {
		return bres, nil
	}
	if err != nil {
		return nil, err
	}
	return res, berr
}
