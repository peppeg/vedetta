package server

import (
	"vedetta/config"
	"vedetta/internal/search"
)

// PapersSearch is the search of the Deep's search_papers tool for cfg, nil when
// the switch is off (VEDETTA_DEEP_LOOP_PAPERS, or Settings). Startup and the
// settings save both use it.
func PapersSearch(cfg *config.Config) search.Provider {
	if !cfg.DeepLoopPapers {
		return nil
	}
	return search.NewPapersProvider(cfg.OpenAlexAPIKey)
}
