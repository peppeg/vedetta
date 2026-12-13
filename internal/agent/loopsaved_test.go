package agent

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"vedetta/internal/reader"
)

// failingOn opens every page but one.
type failingOn struct {
	reader.Reader
	bad string
}

func (f failingOn) Read(ctx context.Context, u string) (*reader.Document, error) {
	if u == f.bad {
		return nil, errors.New("HTTP 404 Not Found")
	}
	return f.Reader.Read(ctx, u)
}

// «Pages read» is saved as data too, with the dates the page declares, and the
// pages that did not open (map §4, item 00, D6).
func TestDeepLoop_SavedPages(t *testing.T) {
	const dated, gone = "https://real.test/diretta", "https://real.test/sparita"
	rd := failingOn{bad: gone, Reader: &mockReader{docs: map[string]reader.Document{
		dated: {Title: "La diretta", URL: dated, Content: "Le notizie della diretta.",
			Metadata: map[string]string{reader.MetaPublished: "2019-05-18", reader.MetaModified: "2019-06-26", reader.MetaDatesRead: "true"}},
	}}}
	s := &scriptedLLM{models: halogenTestModels, turns: []string{
		callTurn("c1", "read", `{"url":"`+dated+`"}`),
		callTurn("c2", "read", `{"url":"`+gone+`"}`),
		contentTurn("La diretta è iniziata ([diretta](" + dated + ")). " + prose(40)),
	}}
	run, stats := runLoopMetaWith(t, http.HandlerFunc(s.handler), &mockSearchProvider{}, rd)
	if run.err != nil {
		t.Fatal(run.err)
	}
	if len(stats.Pages) != 1 {
		t.Fatalf("pages = %+v", stats.Pages)
	}
	p := stats.Pages[0]
	if p.N != 1 || p.URL != dated || p.Title != "La diretta" || p.Published != "2019-05-18" || p.Modified != "2019-06-26" || p.Partial || p.FromMemory || p.ReadAt == "" {
		t.Errorf("page = %+v", p)
	}
	if len(stats.UnreadablePages) != 1 || stats.UnreadablePages[0].URL != gone || !strings.Contains(stats.UnreadablePages[0].Reason, "404") {
		t.Errorf("unreadable = %+v", stats.UnreadablePages)
	}
	answer, _ := SplitNotes(run.answer)
	links, ok := ResearchLinks(answer, &stats)
	if !ok || len(links) != 1 || links[0] != (ResearchLink{URL: dated, State: LinkRead}) {
		t.Errorf("links = %+v, %t", links, ok)
	}
}

func TestResearchLinks(t *testing.T) {
	loop := &LoopStats{
		PagesRead:    1,
		Pages:        []PageRead{{N: 1, URL: "https://a.test/read"}},
		RemovedPages: []PageRead{{URL: "https://a.test/taken-out"}},
		LinkStates:   map[string]string{"https://a.test/checked": "checked", "https://a.test/home": "address", "https://a.test/taken-out": "partial"},
	}
	answer := "One [x](https://a.test/read), two [y](https://a.test/checked) and [x again](https://a.test/read/), " +
		"three [z](https://a.test/never), four [w](https://a.test/taken-out), five [https://a.test/home]."
	links, ok := ResearchLinks(answer, loop)
	want := []ResearchLink{
		{"https://a.test/read", "read"}, {"https://a.test/checked", "checked"}, {"https://a.test/never", "unread"},
		{"https://a.test/taken-out", "partial"}, {"https://a.test/home", "address"}, // taken out: the link check's state (spec 0.4.4 R03)
	}
	if !ok || len(links) != len(want) {
		t.Fatalf("links = %+v, %t", links, ok)
	}
	for i := range want {
		if links[i] != want[i] {
			t.Errorf("link %d = %+v, want %+v", i, links[i], want[i])
		}
	}
	// Saved before the pages were data: nothing can be said.
	if _, ok := ResearchLinks(answer, &LoopStats{PagesRead: 3}); ok {
		t.Error("an old answer")
	}
	// No page read: every link is what the check said, or unread.
	if links, ok := ResearchLinks("[z](https://a.test/never)", &LoopStats{}); !ok || len(links) != 1 || links[0].State != "unread" {
		t.Errorf("no page read: %+v %t", links, ok)
	}
}

func TestSplitNotes(t *testing.T) {
	a, n := SplitNotes("The answer.\n\n" + NotesMarker + "\n\n*A note.*\n")
	if a != "The answer." || n != "*A note.*" {
		t.Errorf("%q / %q", a, n)
	}
	if a, n := SplitNotes("Only an answer.\n"); a != "Only an answer." || n != "" {
		t.Errorf("%q / %q", a, n)
	}
}

func TestShortReason(t *testing.T) {
	long := "failed: " + strings.Repeat("x", 300) + "\nsecond line"
	if r := shortReason(long); len([]rune(r)) != 201 || strings.Contains(r, "\n") {
		t.Errorf("%d %q", len([]rune(r)), r)
	}
}
