package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"vedetta/internal/cache"
	"vedetta/internal/reader"
	"vedetta/internal/search"
	"vedetta/internal/storage"
)

// Spec 0.4.4, R03: a page taken out of the conversation (makeRoom) is not a page
// read, in any path: the answer it was taken out of, the page reopened, the
// follow-ups, the API.

const (
	p1URL      = "https://real.test/p1"
	p2URL      = "https://real.test/p2"
	onlyInP2   = "https://solo-in-p2.test/documento"
	alsoInP1   = "https://anche-in-p1.test/documento"
	inAPreview = "https://anche-in-anteprima.test/documento"
)

// pagesWithAddresses are the two pages of twoPages, with addresses written in them:
// one only in the second, one in both, one in the second and in a preview.
func pagesWithAddresses() *mockReader {
	return &mockReader{docs: map[string]reader.Document{
		p1URL: {Title: "P1", URL: p1URL, Content: varied(20000, "pagina uno") + "\nVedi " + alsoInP1 + "\n"},
		p2URL: {Title: "P2", URL: p2URL, Content: varied(30000, "pagina due") + "\nVedi " + onlyInP2 + ", " + alsoInP1 + " e " + inAPreview + "\n"},
	}}
}

// removedRun reads both pages; the server refuses the conversation with the second
// one, which is taken out, and the answer links all of them.
func removedRun(t *testing.T) (loopRun, LoopStats) {
	t.Helper()
	sp := &mockSearchProvider{results: []search.Result{{Title: "Anteprima", URL: "https://real.test/anteprima", Content: "Ne parla anche " + inAPreview}}}
	r := &refusingLLM{over: 40000, scriptedLLM: scriptedLLM{models: halogenTestModels, turns: []string{
		callTurn("c0", "search", `{"query":"pagine"}`),
		callTurn("c1", "read", `{"url":"`+p1URL+`"}`),
		callTurn("c2", "read", `{"url":"`+p2URL+`"}`),
		contentTurn("Dalla [pagina uno](" + p1URL + ") e dalla [pagina due](" + p2URL + "); vedi [solo](" + onlyInP2 + "), [anche](" + alsoInP1 + ") e [anteprima](" + inAPreview + "). " + prose(40)),
	}}}
	run, stats := runLoopMetaWith(t, http.HandlerFunc(r.serve), sp, pagesWithAddresses())
	if run.err != nil {
		t.Fatal(run.err)
	}
	if r.refused != 1 || stats.PagesRemoved != 1 {
		t.Fatalf("refused %d, removed %d: the scene did not happen", r.refused, stats.PagesRemoved)
	}
	return run, stats
}

// reopenedRead is what the page reopened counts as read (index.html, reopen): the
// read calls saved "ok", without the pages listed as taken out.
func reopenedRead(loop *LoopStats) map[string]bool {
	removed := map[string]bool{}
	for _, p := range loop.RemovedPages {
		removed[normalizeLinkURL(p.URL)] = true
	}
	read := map[string]bool{}
	for _, c := range loop.CallsDetail {
		if k := normalizeLinkURL(c.URL); c.Tool == "read" && c.Result == "ok" && c.URL != "" && !removed[k] {
			read[k] = true
		}
	}
	return read
}

// pageLinkState is the mark of a link on the page (index.html, linkState).
func pageLinkState(read map[string]bool, states map[string]string, u string) string {
	k := normalizeLinkURL(u)
	if read[k] {
		return LinkRead
	}
	for raw, s := range states {
		if normalizeLinkURL(raw) == k {
			return s
		}
	}
	return linkUnread
}

// Tests 1 and 5: the call is saved "removed"; live, reopened and through the API the
// same pages are read and the links have the same marks, the removed page's link the
// state of the link check.
func TestDeepLoop_RemovedPageIsNotRead(t *testing.T) {
	run, stats := removedRun(t)
	var c2 *loopCall
	for i := range stats.CallsDetail {
		if stats.CallsDetail[i].URL == p2URL {
			c2 = &stats.CallsDetail[i]
		}
	}
	if c2 == nil || c2.Result != "removed" {
		t.Fatalf("the read call of the page taken out: %+v", c2)
	}
	if stats.PagesRead != 1 || len(stats.Pages) != 1 || len(stats.RemovedPages) != 1 || stats.RemovedPages[0].URL != p2URL {
		t.Fatalf("pages %+v, removed %+v", stats.Pages, stats.RemovedPages)
	}

	done := doneOf(t, run)
	live := map[string]bool{}
	for _, u := range done["pages_read"].([]string) {
		live[normalizeLinkURL(u)] = true
	}
	reopened := reopenedRead(&stats)
	if len(live) != 1 || !live[normalizeLinkURL(p1URL)] || len(reopened) != len(live) || !reopened[normalizeLinkURL(p1URL)] {
		t.Fatalf("read live %v, reopened %v: want the first page only, in both", live, reopened)
	}

	answer, _ := SplitNotes(run.answer)
	links, ok := ResearchLinks(answer, &stats)
	if !ok {
		t.Fatal("the API cannot say the links' states")
	}
	liveStates, _ := done["link_states"].(map[string]string)
	for _, l := range links {
		page := pageLinkState(live, liveStates, l.URL)
		if l.State != page || l.State != pageLinkState(reopened, stats.LinkStates, l.URL) {
			t.Errorf("link %s: API %q, live %q", l.URL, l.State, page)
		}
		if normalizeLinkURL(l.URL) == normalizeLinkURL(p2URL) && l.State == LinkRead {
			t.Errorf("the link to the page taken out is %q", l.State)
		}
	}
}

// Tests 3 and 4: an address written only in the page taken out is no longer seen,
// and its link goes; one also in another page or in a preview stays.
func TestDeepLoop_RemovedPageAddresses(t *testing.T) {
	run, _ := removedRun(t)
	answer, _ := SplitNotes(run.answer)
	if strings.Contains(answer, onlyInP2) {
		t.Errorf("an address seen only in the page taken out is still a link: %q", answer)
	}
	for _, u := range []string{alsoInP1, inAPreview, p1URL} {
		if !strings.Contains(answer, u) {
			t.Errorf("%s, also in what the model kept, lost its link: %q", u, answer)
		}
	}
}

// followUpCache holds both pages, as a cache does after a research.
func followUpCache(t *testing.T) *cache.Session {
	t.Helper()
	store, err := cache.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	c := cache.New(store, cache.ModeRecord, time.Hour, time.Hour)
	wrapped := c.Session().WrapReader(pagesWithAddresses())
	for _, u := range []string{p1URL, p2URL} {
		if _, err := wrapped.Read(context.Background(), u); err != nil {
			t.Fatal(err)
		}
	}
	return c.Session()
}

func historyOf(t *testing.T, loop *LoopStats) []storage.TurnMessage {
	t.Helper()
	meta, err := json.Marshal(AnswerMeta{Loop: loop})
	if err != nil {
		t.Fatal(err)
	}
	return []storage.TurnMessage{{Role: "assistant", Query: "Le pagine", Content: "Risposta.", Meta: meta}}
}

// listedAndEvidence are the earlier pages told to the model, and those whose text
// counts as seen.
func listedAndEvidence(pages []sessionPage) (listed, evidence []string) {
	for _, p := range pages {
		listed = append(listed, p.URL)
		if p.Text != "" {
			evidence = append(evidence, p.URL)
		}
	}
	return listed, evidence
}

func historyOfAll(t *testing.T, loops ...*LoopStats) []storage.TurnMessage {
	t.Helper()
	var out []storage.TurnMessage
	for _, l := range loops {
		out = append(out, historyOf(t, l)...)
	}
	return out
}

// Tests 2, 6 and 7: the follow-ups.
func TestFollowUp_RemovedPages(t *testing.T) {
	cs := followUpCache(t)
	_, stats := removedRun(t)
	calls := func(r2 string) []loopCall {
		return []loopCall{{Tool: "read", URL: p1URL, Result: "ok"}, {Tool: "read", URL: p2URL, Result: r2}}
	}
	old := &LoopStats{PagesRead: 1, PagesRemoved: 1, CallsDetail: calls("ok")}
	both := []string{p1URL, p2URL}
	cases := []struct {
		name                        string
		loops                       []*LoopStats
		listed, evidence, readFirst []string
		uncertain                   []string // listed as pages of earlier turns, not read
	}{
		// (2) the answer above, as it was saved
		{"saved now", []*LoopStats{&stats}, []string{p1URL}, []string{p1URL}, []string{p1URL}, nil},
		// (6) the call still "ok", the page listed as taken out (saved 3/12 to 0.4.4)
		{"ok but listed", []*LoopStats{{PagesRead: 1, PagesRemoved: 1, CallsDetail: calls("ok"),
			Pages: []PageRead{{N: 1, URL: p1URL}}, RemovedPages: []PageRead{{URL: p2URL}}}}, []string{p1URL}, []string{p1URL}, []string{p1URL}, nil},
		// (7) before 3/12: only the count. No page of that answer is evidence nor read
		// for the links; they stay listed for the model, as pages of earlier turns
		// (Astra's review of 0.4.4, choice 2).
		{"before 3/12", []*LoopStats{old}, both, nil, nil, both},
		// the same, with the second page read again by a later answer: that one counts
		{"before 3/12, read again", []*LoopStats{old, {PagesRead: 1, CallsDetail: []loopCall{{Tool: "read", URL: p2URL, Result: "ok"}}}},
			both, []string{p2URL}, []string{p2URL}, []string{p1URL}},
		// nothing taken out: both count
		{"none taken out", []*LoopStats{{PagesRead: 2, CallsDetail: calls("ok")}}, both, both, both, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			history := historyOfAll(t, tc.loops...)
			pages, _, _ := sessionPages(history, cs)
			listed, evidence := listedAndEvidence(pages)
			if strings.Join(listed, " ") != strings.Join(tc.listed, " ") || strings.Join(evidence, " ") != strings.Join(tc.evidence, " ") {
				t.Errorf("earlier pages: listed %v, evidence %v; want %v, %v", listed, evidence, tc.listed, tc.evidence)
			}
			var uncertain []string
			for _, p := range pages {
				if p.uncertain {
					uncertain = append(uncertain, p.URL)
				}
			}
			if strings.Join(uncertain, " ") != strings.Join(tc.uncertain, " ") {
				t.Errorf("pages of earlier turns: %v, want %v", uncertain, tc.uncertain)
			}
			note := earlierPagesNote(pages, false)
			for _, p := range pages {
				head := "Pages read earlier"
				if p.uncertain {
					head = "Pages from earlier turns"
				}
				if i, j := strings.Index(note, head), strings.Index(note, p.URL); i < 0 || j < i {
					t.Errorf("%s not under %q in the note:\n%s", p.URL, head, note)
				}
			}
			if len(tc.uncertain) == len(pages) && strings.Contains(note, "Pages read earlier") {
				t.Errorf("the note calls read pages of which that is not known:\n%s", note)
			}
			before := pagesReadBefore(history)
			if len(before) != len(tc.readFirst) {
				t.Errorf("pages read before: %v, want %v", before, tc.readFirst)
			}
			for _, u := range tc.readFirst {
				if before[normalizeLinkURL(u)] == "" {
					t.Errorf("pages read before: %v, want %v", before, tc.readFirst)
				}
			}
		})
	}
}
