package agent

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"vedetta/internal/search"
)

// papersSearch is a papers service that always finds the same paper.
type papersSearch struct{ queries []string }

func (p *papersSearch) Name() string { return "papers" }
func (p *papersSearch) Search(_ context.Context, q string, _ search.Options) ([]search.Result, error) {
	p.queries = append(p.queries, q)
	return []search.Result{{
		Title:   "DNA signatures of the Shroud of Turin",
		URL:     "https://doi.org/10.1038/s41598-026-60684-7",
		Content: "Authors: Gianni Barcaccia · Published: 2026-07-09 · In: Scientific Reports · Cited by: 2\nFree full text: https://www.nature.com/articles/s41598-026-60684-7.pdf",
		Engine:  "openalex",
	}}, nil
}

func toolNames(body map[string]interface{}) []string {
	var names []string
	tools, _ := body["tools"].([]interface{})
	for _, t := range tools {
		f, _ := t.(map[string]interface{})["function"].(map[string]interface{})
		n, _ := f["name"].(string)
		names = append(names, n)
	}
	return names
}

func systemText(body map[string]interface{}) string {
	msgs, _ := body["messages"].([]interface{})
	first, _ := msgs[0].(map[string]interface{})
	s, _ := first["content"].(string)
	return s
}

func TestDeepLoop_PapersToolOn(t *testing.T) {
	ps := &papersSearch{}
	s := &scriptedLLM{models: halogenTestModels, turns: []string{
		callTurn("c1", "search_papers", `{"query":"Shroud of Turin DNA"}`),
		contentTurn("Ho trovato uno studio recente sul tema. " + prose(40)),
	}}
	run, stats := runLoopMetaWith(t, http.HandlerFunc(s.handler), &mockSearchProvider{}, &mockReader{}, func(e *Engine) { e.SetPapersSearch(ps) })
	if run.err != nil {
		t.Fatal(run.err)
	}
	if got := strings.Join(toolNames(s.bodies[0]), ","); got != "search,read,search_papers" {
		t.Errorf("tools offered: %s", got)
	}
	if sys := systemText(s.bodies[0]); !strings.Contains(sys, "three tools: search(query, lang), search_papers(query) and read(url)") {
		t.Errorf("system prompt: %s", sys)
	}
	if len(ps.queries) != 1 || ps.queries[0] != "Shroud of Turin DNA" {
		t.Errorf("papers service asked %v", ps.queries)
	}
	role, content := lastUserOrTool(s.bodies[1])
	if role != "tool" || !strings.Contains(content, `Papers for "Shroud of Turin DNA"`) ||
		!strings.Contains(content, "https://doi.org/10.1038/s41598-026-60684-7") || !strings.Contains(content, "Free full text:") {
		t.Errorf("tool result (%s): %s", role, content)
	}
	if len(stats.CallsDetail) != 1 || stats.CallsDetail[0].Tool != "search_papers" || stats.CallsDetail[0].Result != "ok" ||
		stats.CallsDetail[0].Query != "Shroud of Turin DNA" || stats.Searches != 1 {
		t.Errorf("calls %+v, searches %d", stats.CallsDetail, stats.Searches)
	}
}

func TestDeepLoop_PapersToolOff(t *testing.T) {
	s := &scriptedLLM{models: halogenTestModels, turns: []string{
		callTurn("c1", "search_papers", `{"query":"Shroud of Turin DNA"}`), // a model that invents the tool
		contentTurn("Non ho trovato fonti. " + prose(40)),
	}}
	run, stats := runLoopMetaWith(t, http.HandlerFunc(s.handler), &mockSearchProvider{}, &mockReader{})
	if run.err != nil {
		t.Fatal(run.err)
	}
	if got := strings.Join(toolNames(s.bodies[0]), ","); got != "search,read" {
		t.Errorf("tools offered: %s", got)
	}
	if sys := systemText(s.bodies[0]); !strings.Contains(sys, "two tools: search(query, lang) and read(url)") || strings.Contains(sys, "search_papers") {
		t.Errorf("system prompt: %s", sys)
	}
	if _, content := lastUserOrTool(s.bodies[1]); !strings.Contains(content, `there is no tool "search_papers". The tools are search and read.`) {
		t.Errorf("tool result: %s", content)
	}
	if len(stats.CallsDetail) != 1 || stats.CallsDetail[0].Result != "error" || stats.Searches != 0 {
		t.Errorf("calls %+v, searches %d", stats.CallsDetail, stats.Searches)
	}
}
