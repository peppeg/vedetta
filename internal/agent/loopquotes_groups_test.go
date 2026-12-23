package agent

// The quote turn in groups (docs/SPEC_CITAZIONI_A_GRUPPI.md).

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"vedetta/internal/llm"
	"vedetta/internal/reader"
	"vedetta/internal/search"
	"vedetta/internal/storage"
)

func TestNextQuoteGroup(t *testing.T) {
	const long = 8 * time.Minute
	for _, c := range []struct {
		left      int
		per, rest time.Duration
		want      int
	}{
		{1, 0, long, 1}, {10, 0, long, 10}, {11, 0, long, 8}, {100, 0, long, 8}, // the first group
		{33, 1300 * time.Millisecond, long, 33}, // a fast model: two requests in all
		{33, 6 * time.Second, long, 10},
		{33, 16 * time.Second, long, 4},             // never under four
		{12, 6 * time.Second, long, 12},             // two would remain: with these
		{13, 6 * time.Second, long, 10},             // three make a request of their own
		{33, 6 * time.Second, 30 * time.Second, 5},  // what fits in the time left
		{33, 16 * time.Second, 50 * time.Second, 0}, // not even four
		{2, 16 * time.Second, 40 * time.Second, 2},  // the last ones
		{33, time.Second, -time.Second, 0},          // no time left
		{90, time.Nanosecond, long, 90},             // no overflow
	} {
		if got := nextQuoteGroup(c.left, c.per, c.rest); got != c.want {
			t.Errorf("nextQuoteGroup(%d, %s, %s) = %d, want %d", c.left, c.per, c.rest, got, c.want)
		}
	}
}

var groupWords = strings.Fields("acciaio bronzo cemento diamante ebano ferro granito iridio lana marmo nichel ottone piombo quarzo rame sughero titanio uranio vetro zinco argento basalto carbone cristallo gesso ghisa legno mercurio mica oro platino resina sabbia sale seta stagno tufo velluto zolfo ambra corallo")

func groupSentence(i int) string {
	return fmt.Sprintf("Il magazzino conserva un grande blocco di %s nella sala chiamata %s del palazzo.", groupWords[i%41], groupWords[(i*7+3)%41])
}

// groupServer answers a research that reads one page with n sentences and copies them; each
// quote request goes to reply, with its number and its sentences.
type groupServer struct {
	mu       sync.Mutex
	groups   [][]string // the sentences of each quote request
	prefixes []string   // each request up to its sentences
	n, calls int
	reply    func(i int, sentences []string, w http.ResponseWriter, r *http.Request)
}

func sse(w http.ResponseWriter, line string) {
	_, _ = w.Write([]byte("data: " + line + "\n\n"))
	w.(http.Flusher).Flush()
}

func chunk(text string) string { // a piece of a reply that goes on
	t, _ := json.Marshal(text)
	return fmt.Sprintf(`{"choices":[{"delta":{"content":%s}}]}`, t)
}

func goodLines(sentences []string) string {
	var b strings.Builder
	for i, s := range sentences {
		fmt.Fprintf(&b, "%d | P1 | \"%s\"\n", i+1, s)
	}
	return b.String()
}

func good(_ int, sentences []string, w http.ResponseWriter, _ *http.Request) {
	sse(w, contentTurn(goodLines(sentences)))
	sse(w, "[DONE]")
}

func (g *groupServer) text(sep string) string {
	var out []string
	for i := 0; i < g.n; i++ {
		out = append(out, groupSentence(i))
	}
	return strings.Join(out, sep)
}

func (g *groupServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		if strings.HasSuffix(r.URL.Path, "/models") {
			_, _ = w.Write([]byte(halogenTestModels))
			return
		}
		http.NotFound(w, r)
		return
	}
	body, _ := io.ReadAll(r.Body)
	var m map[string]interface{}
	_ = json.Unmarshal(body, &m)
	w.Header().Set("Content-Type", "text/event-stream")
	_, last := lastUserOrTool(m)
	if head, list, ok := strings.Cut(last, "\nSENTENCES:\n"); ok {
		var sentences []string
		for _, line := range strings.Split(strings.TrimSpace(list), "\n") {
			_, s, _ := strings.Cut(line, ". ")
			sentences = append(sentences, s)
		}
		msgs := m["messages"].([]interface{})
		before, _ := json.Marshal(msgs[:len(msgs)-1])
		g.mu.Lock()
		i := len(g.groups)
		g.groups = append(g.groups, sentences)
		g.prefixes = append(g.prefixes, string(before)+head)
		g.mu.Unlock()
		g.reply(i, sentences, w, r)
		return
	}
	g.mu.Lock()
	g.calls++
	first := g.calls == 1
	g.mu.Unlock()
	if first {
		sse(w, callTurn("c1", "read", `{"url":"`+quoteTestURL+`"}`))
	} else {
		sse(w, contentTurn(g.text("\n\n")))
	}
	sse(w, "[DONE]")
}

func (g *groupServer) sizes() []int {
	var out []int
	for _, s := range g.groups {
		out = append(out, len(s))
	}
	return out
}

func (g *groupServer) run(t *testing.T) (loopRun, LoopStats) {
	t.Helper()
	rd := &mockReader{docs: map[string]reader.Document{quoteTestURL: {Title: "Magazzino", URL: quoteTestURL, Content: g.text("\n")}}}
	run, stats := runLoopMetaWith(t, g, &mockSearchProvider{results: []search.Result{{Title: "Magazzino", URL: quoteTestURL}}}, rd,
		func(e *Engine) { e.SetDeepLoopQuotes(true) })
	if run.err != nil {
		t.Fatal(run.err)
	}
	if got := strings.TrimSpace(withoutNotes(run.answer)); got != g.text("\n\n") {
		t.Errorf("the answer changed:\n%q", got)
	}
	if partial, _ := doneData(t, run)["partial"].(bool); partial {
		t.Error("the final event says partial")
	}
	return run, stats
}

// states checks that the sentences are all there, in order, and that the first (from, to) are found.
func (g *groupServer) states(t *testing.T, items []QuoteItem, found func(i int) bool) {
	t.Helper()
	if len(items) != g.n {
		t.Fatalf("%d items, want %d", len(items), g.n)
	}
	for i, it := range items {
		want := quoteUnasked
		if found(i) {
			want = quoteFound
		}
		if it.Sentence != groupSentence(i) || it.State != want {
			t.Errorf("item %d: %s %q, want %s %q", i, it.State, it.Sentence, want, groupSentence(i))
		}
	}
}

func shortQuotesDeadline(t *testing.T, d time.Duration) {
	prev := loopQuotesDeadline
	loopQuotesDeadline = d
	t.Cleanup(func() { loopQuotesDeadline = prev })
}

func TestQuoteGroups_Sizes(t *testing.T) {
	for n, want := range map[int][]int{10: {10}, 11: {8, 3}, 41: {8, 33}} {
		g := &groupServer{n: n, reply: good}
		run, stats := g.run(t)
		if got := g.sizes(); !reflect.DeepEqual(got, want) {
			t.Errorf("%d sentences: groups %v, want %v", n, got, want)
		}
		if stats.Quotes != "done" || stats.QuoteStopped != "" || stats.QuoteLines != n || len(stats.QuoteGroups) != len(want) {
			t.Errorf("%d sentences: %q stopped %q lines %d groups %+v", n, stats.Quotes, stats.QuoteStopped, stats.QuoteLines, stats.QuoteGroups)
		}
		g.states(t, stats.QuoteItems, func(int) bool { return true })
		if !strings.Contains(run.answer, fmt.Sprintf("lette: %d di %d.", n, n)) || strings.Contains(run.answer, "non controllate") {
			t.Errorf("%d sentences, the note: %q", n, run.answer)
		}
		for _, p := range g.prefixes { // the server can keep what comes before the sentences
			if p != g.prefixes[0] {
				t.Error("two groups do not start from the same conversation")
			}
		}
	}
}

// The time ends in the middle of a line of the second group: what arrived whole stays.
func TestQuoteGroups_TimeEnds(t *testing.T) {
	shortQuotesDeadline(t, 700*time.Millisecond)
	g := &groupServer{n: 20, reply: func(i int, s []string, w http.ResponseWriter, r *http.Request) {
		if i == 0 {
			good(i, s, w, r)
			return
		}
		lines := strings.SplitAfter(goodLines(s), "\n")
		sse(w, chunk(lines[0]+lines[1]+lines[2][:len(lines[2])-12]))
		<-r.Context().Done()
	}}
	run, stats := g.run(t)
	if stats.Quotes != "partial" || stats.QuoteStopped != quoteStopTime {
		t.Fatalf("quotes %q, stopped %q", stats.Quotes, stats.QuoteStopped)
	}
	g.states(t, stats.QuoteItems, func(i int) bool { return i < 10 })
	if !strings.Contains(run.answer, "lette: 10 di 10.") || !strings.Contains(run.answer, "Frasi non controllate, perché il tempo è finito: 10.") {
		t.Errorf("the note: %q", run.answer)
	}
	if items := doneQuotes(t, run); len(items) != 20 {
		t.Errorf("the page does not get the sentences checked: %d", len(items))
	}
	bib := ""
	for _, ev := range run.events {
		if ev.Type == EventBibliography {
			bib += ev.Data.(string)
		}
	}
	if !strings.Contains(bib, "### Citazioni") {
		t.Errorf("no list of the quotes: %q", bib)
	}
	if b := stats.basis(); b.quotes != 10 {
		t.Errorf("the provenance counts %d sentences found", b.quotes)
	}
}

func TestQuoteGroups_ServerFails(t *testing.T) {
	broken := func(w http.ResponseWriter) { http.Error(w, `{"error":"the server broke"}`, http.StatusBadRequest) }
	g := &groupServer{n: 20, reply: func(i int, s []string, w http.ResponseWriter, r *http.Request) {
		if i == 0 {
			good(i, s, w, r)
			return
		}
		broken(w)
	}}
	run, stats := g.run(t)
	if stats.Quotes != "partial" || stats.QuoteStopped != quoteStopError || len(g.groups) != 2 {
		t.Errorf("quotes %q, stopped %q, groups %v", stats.Quotes, stats.QuoteStopped, g.sizes())
	}
	g.states(t, stats.QuoteItems, func(i int) bool { return i < 8 })
	if !strings.Contains(run.answer, "perché il modello ha smesso di rispondere: 12.") {
		t.Errorf("the note: %q", run.answer)
	}

	g = &groupServer{n: 20, reply: func(_ int, _ []string, w http.ResponseWriter, _ *http.Request) { broken(w) }}
	run, stats = g.run(t)
	if stats.Quotes != "error" || stats.QuoteItems != nil || len(g.groups) != 1 {
		t.Errorf("the first fails: quotes %q, %d items, groups %v", stats.Quotes, len(stats.QuoteItems), g.sizes())
	}
	if !strings.Contains(run.answer, "non ha avuto una risposta utilizzabile") {
		t.Errorf("the note: %q", run.answer)
	}
}

func TestQuoteGroups_OutOfFormat(t *testing.T) {
	bad := func(w http.ResponseWriter, s []string) {
		sse(w, contentTurn(goodLines(s[:1])+"Non saprei dire delle altre.")) // one line of the group is not enough
		sse(w, "[DONE]")
	}
	g := &groupServer{n: 30, reply: func(i int, s []string, w http.ResponseWriter, r *http.Request) {
		if i == 0 {
			bad(w, s)
			return
		}
		good(i, s, w, r)
	}}
	run, stats := g.run(t)
	if stats.Quotes != "partial" || stats.QuoteStopped != quoteStopFormat {
		t.Errorf("quotes %q, stopped %q", stats.Quotes, stats.QuoteStopped)
	}
	g.states(t, stats.QuoteItems, func(i int) bool { return i >= 8 })
	if !strings.Contains(run.answer, "non ha risposto nel formato chiesto: 8.") {
		t.Errorf("the note: %q", run.answer)
	}

	// slow enough to have small groups: after two bad replies no more is asked
	g = &groupServer{n: 40, reply: func(_ int, s []string, w http.ResponseWriter, _ *http.Request) {
		time.Sleep(160 * time.Millisecond)
		bad(w, s)
	}}
	shortQuotesDeadline(t, 400*time.Millisecond) // the second group has room for about a dozen
	_, stats = g.run(t)
	if stats.Quotes != "format" || stats.QuoteStopped != quoteStopFormat || len(g.groups) != 2 {
		t.Errorf("quotes %q, stopped %q, groups %v", stats.Quotes, stats.QuoteStopped, g.sizes())
	}
}

// The Stop during the second group: the first stays, and the research is a stopped one.
func TestQuoteGroups_Stop(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	g := &groupServer{n: 20, reply: func(i int, s []string, w http.ResponseWriter, r *http.Request) {
		if i == 0 {
			good(i, s, w, r)
			return
		}
		cancel()
		<-r.Context().Done()
	}}
	llm.ForgetLimits()
	srv := httptest.NewServer(g)
	defer srv.Close()
	store, err := storage.NewStorage(filepath.Join(t.TempDir(), "stop.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	rd := &mockReader{docs: map[string]reader.Document{quoteTestURL: {Title: "Magazzino", URL: quoteTestURL, Content: g.text("\n")}}}
	engine := NewEngine(&mockSearchProvider{}, rd, llm.NewClient(srv.URL, "", "m"), store)
	engine.SetDeepLoopQuotes(true)
	id := ""
	_ = engine.ExecuteDeepPath(ctx, SearchParams{Query: "Che cosa c'è nel magazzino?", Mode: "deep", AnswerLanguage: "it"}, func(ev Event) error {
		if ev.Type == EventSession {
			id = ev.Data.(map[string]string)["session_id"]
		}
		return nil
	})
	detail, err := store.GetSession(id)
	if err != nil || detail == nil || len(detail.Messages) == 0 {
		t.Fatalf("nothing saved: %v", err)
	}
	msg := detail.Messages[len(detail.Messages)-1]
	var meta AnswerMeta
	if err := json.Unmarshal(msg.Meta, &meta); err != nil || meta.Loop == nil {
		t.Fatal(err)
	}
	if meta.Loop.Quotes != "partial" || meta.Loop.QuoteStopped != quoteStopUser || msg.Outcome != storage.OutcomeStopped {
		t.Errorf("quotes %q, stopped %q, outcome %q", meta.Loop.Quotes, meta.Loop.QuoteStopped, msg.Outcome)
	}
	g.states(t, meta.Loop.QuoteItems, func(i int) bool { return i < 8 })
	if !strings.Contains(msg.Content, "perché la ricerca è stata fermata: 12.") {
		t.Errorf("the note: %q", msg.Content)
	}
}

// Over the most sentences asked, the note says how many were left, apart from those the turn lost.
func TestQuotesNote_Left(t *testing.T) {
	items := make([]QuoteItem, 112)
	for i := range items {
		items[i].State = quoteFound
		if i >= 90 {
			items[i].State = quoteUnasked
		}
	}
	note := quotesNote("it", LoopStats{Quotes: "partial", QuoteStopped: quoteStopRoom, QuoteItems: items})
	for _, want := range []string{"90 di 90.", "non c'era più posto nella conversazione: 10.", "al massimo 100: 12."} {
		if !strings.Contains(note, want) {
			t.Errorf("the note lacks %q: %q", want, note)
		}
	}
	for i := 90; i < 100; i++ {
		items[i].State = quoteNone
	}
	note = quotesNote("it", LoopStats{Quotes: "done", QuoteItems: items})
	if !strings.Contains(note, "90 di 100.") || !strings.Contains(note, "al massimo 100: 12.") || strings.Count(note, "non controllate") != 1 {
		t.Errorf("done, over the cap: %q", note)
	}
	for _, why := range []string{quoteStopTime, quoteStopUser, quoteStopError, quoteStopFormat, quoteStopRoom} {
		for _, lang := range []string{"it", "en", "de", "fr", "es"} {
			if m := StepMessage(lang, "loop_quotes_left_"+why, 3); !strings.Contains(m, ": 3.") && !strings.Contains(m, " : 3.") {
				t.Errorf("%s %s: %q", lang, why, m)
			}
		}
	}
}
