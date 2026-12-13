package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"vedetta/internal/cache"
	"vedetta/internal/llm"
	"vedetta/internal/reader"
	"vedetta/internal/search"
	"vedetta/internal/storage"
)

// Spec 0.4.4, R01: a follow-up counts as seen only the text of an earlier page the
// model had in its turn, not the rest of a page cut because it did not fit, nor a
// copy in the cache that is no longer the one it had.

const (
	longURL   = "https://real.test/lunga"
	headFacts = "Il ponte Alfa è lungo 1.234 metri, progettato da Tizio Caio.\n"
	tailFacts = "\nIl valore misurato è 7.391 metri; lo ha progettato Zebedeo Quarantotti.\n"
)

// longPage does not fit in a small model's conversation: its beginning holds one
// number and one name, its end others.
func longPage() reader.Document {
	return reader.Document{URL: longURL, Title: "La pagina lunga", Content: headFacts + varied(150000, "parte") + tailFacts, ExtractedAt: time.Now()}
}

// conversation is two questions in one session, with the cache and the switch of
// the earlier pages on, like at home.
type conversation struct {
	t      *testing.T
	s      *scriptedLLM
	store  *storage.Storage
	cache  *cache.Cache
	engine *Engine
	sid    string
}

func newConversation(t *testing.T, rd reader.Reader, turns ...string) *conversation {
	t.Helper()
	llm.ForgetLimits()
	s := &scriptedLLM{models: `{"data":[{"id":"m","context_length":32768}]}`, turns: turns}
	srv := httptest.NewServer(http.HandlerFunc(s.handler))
	t.Cleanup(srv.Close)
	store, err := storage.NewStorage(filepath.Join(t.TempDir(), "conv.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	cs, err := cache.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	c := cache.New(cs, cache.ModeRecord, time.Hour, time.Hour)
	sp := &mockSearchProvider{results: []search.Result{{Title: "Ponti", URL: "https://real.test/ponti", Content: "Un elenco di ponti ad arco."}}}
	engine := NewEngine(sp, rd, llm.NewClient(srv.URL, "", "m"), store)
	engine.SetDeepLoopMaxCalls(40)
	engine.SetCache(c)
	engine.SetDeepLoopSessionPages(true)
	return &conversation{t: t, s: s, store: store, cache: c, engine: engine}
}

// ask runs one question; it returns the answer, the loop data saved with it, and
// how many requests the model got.
func (c *conversation) ask(q string) (string, LoopStats, int) {
	c.t.Helper()
	before := len(c.s.bodies)
	answer := ""
	err := c.engine.ExecuteDeepPath(context.Background(), SearchParams{Query: q, SessionID: c.sid, Mode: "deep", AnswerLanguage: "it"},
		func(ev Event) error {
			switch ev.Type {
			case EventSession:
				c.sid = ev.Data.(map[string]string)["session_id"]
			case EventToken:
				answer += ev.Data.(string)
			}
			return nil
		})
	if err != nil {
		c.t.Fatal(err)
	}
	detail, err := c.store.GetSession(c.sid)
	if err != nil || detail == nil || len(detail.Messages) == 0 {
		c.t.Fatalf("nothing saved: %v", err)
	}
	var meta AnswerMeta
	if err := json.Unmarshal(detail.Messages[len(detail.Messages)-1].Meta, &meta); err != nil || meta.Loop == nil {
		c.t.Fatalf("no loop data: %v", err)
	}
	return answer, *meta.Loop, len(c.s.bodies) - before
}

// firstTurn reads the long page, which is cut, and answers.
func firstTurn(t *testing.T, turns ...string) *conversation {
	t.Helper()
	page := longPage()
	c := newConversation(t, &mockReader{docs: map[string]reader.Document{longURL: page}},
		append([]string{callTurn("c1", "read", `{"url":"`+longURL+`"}`), contentTurn("Ecco la pagina. " + prose(20))}, turns...)...)
	_, stats, _ := c.ask("Parlami della pagina lunga")
	if len(stats.Pages) != 1 || !stats.Pages[0].Partial || stats.Pages[0].GivenBytes == 0 || stats.Pages[0].GivenBytes >= len(page.Content) {
		t.Fatalf("the page was not cut in the first turn: %+v", stats.Pages)
	}
	if got := stats.Pages[0].GivenSHA256; got != textSHA256(page.Content[:stats.Pages[0].GivenBytes]) {
		t.Fatalf("given_sha256 %q is not the fingerprint of the beginning given", got)
	}
	return c
}

const memoryFlag = "forse dalla memoria"

// researched is a follow-up that searches before it answers, as the model does.
func researched(id string, answer ...string) []string {
	out := []string{callTurn(id, "search", `{"query":"ponte Alfa"}`)}
	for _, a := range answer {
		out = append(out, contentTurn(a+" "+prose(20)))
	}
	return out
}

// Test 1: a number past the cut does not count in the next turn; one in the
// beginning the model had does.
func TestFollowUp_NumberPastTheCut(t *testing.T) {
	c := firstTurn(t, append(researched("s2", "Il valore misurato è 7.391 metri."), researched("s3", "Il ponte è lungo 1.234 metri.")...)...)
	answer, _, _ := c.ask("E il valore misurato?")
	if !strings.Contains(answer, memoryFlag) || !strings.Contains(answer, "7.391") {
		t.Errorf("a number past the cut, which the model never had, is not flagged: %q", answer)
	}
	answer, _, _ = c.ask("E la lunghezza?")
	if strings.Contains(answer, memoryFlag) {
		t.Errorf("a number in the beginning the model had is flagged: %q", answer)
	}
}

// Test 2: the same for a name, through the review.
func TestFollowUp_NamePastTheCut(t *testing.T) {
	c := firstTurn(t, append(researched("s2", "Lo ha progettato Tizio Caio."),
		append(researched("s3", "Lo ha progettato Zebedeo Quarantotti.", "Non so chi l'abbia progettato."),
			contentTurn("1: KEEP"))...)...) // the last for the check after a rewrite
	c.engine.SetDeepLoopReview(true)
	if _, stats, _ := c.ask("Chi l'ha progettato, secondo l'inizio?"); len(stats.ReviewItems) != 0 {
		t.Errorf("a name in the beginning the model had is sent back: %+v", stats.ReviewItems)
	}
	_, stats, _ := c.ask("Chi l'ha progettato?")
	if len(stats.ReviewItems) != 1 || !strings.Contains(fmt.Sprint(stats.ReviewItems[0]), "Quarantotti") {
		t.Errorf("a name past the cut, which the model never had, is not sent back: %+v", stats.ReviewItems)
	}
}

// Test 3: the copy in the cache changed after the answer: the page does not count,
// stays listed for the model, and the counter says so.
func TestFollowUp_ChangedCopy(t *testing.T) {
	c := firstTurn(t, researched("s2", "Il ponte è lungo 1.234 metri.")...)
	changed := longPage()
	changed.Content = "Pagina rifatta.\n" + changed.Content
	fresh := cache.WithFresh(context.Background())
	if _, err := c.cache.Session().WrapReader(&mockReader{docs: map[string]reader.Document{longURL: changed}}).Read(fresh, longURL); err != nil {
		t.Fatal(err)
	}
	answer, stats, _ := c.ask("E la lunghezza?")
	if !strings.Contains(answer, memoryFlag) {
		t.Errorf("a number from a copy the model never had is not flagged: %q", answer)
	}
	if stats.SessionPagesChanged != 1 || stats.SessionPages != 1 {
		t.Errorf("session pages %d, changed %d; want 1 listed, 1 changed", stats.SessionPages, stats.SessionPagesChanged)
	}
	if q := lastUserText(c.s.bodies[len(c.s.bodies)-1]); !strings.Contains(q, longURL) {
		t.Errorf("the page is no longer listed for the model: %q", q)
	}
}

func lastUserText(body map[string]interface{}) string {
	msgs, _ := body["messages"].([]interface{})
	for i := len(msgs) - 1; i >= 0; i-- {
		if m, _ := msgs[i].(map[string]interface{}); m["role"] == "user" {
			s, _ := m["content"].(string)
			return s
		}
	}
	return ""
}

// givenCache holds one page of 50,000 bytes, read at `read`.
func givenCache(t *testing.T, read time.Time) (*cache.Session, string) {
	t.Helper()
	text := varied(50000, "testo")
	store, err := cache.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	c := cache.New(store, cache.ModeRecord, time.Hour, time.Hour)
	rd := &mockReader{docs: map[string]reader.Document{p1URL: {URL: p1URL, Title: "P1", Content: text, ExtractedAt: read}}}
	if _, err := c.Session().WrapReader(rd).Read(context.Background(), p1URL); err != nil {
		t.Fatal(err)
	}
	return c.Session(), text
}

func answerAt(t *testing.T, at time.Time, loop *LoopStats) storage.TurnMessage {
	t.Helper()
	m := historyOf(t, loop)[0]
	m.CreatedAt = at
	return m
}

func readP1(rec ...PageRead) *LoopStats {
	return &LoopStats{PagesRead: len(rec), Pages: rec, CallsDetail: []loopCall{{Tool: "read", URL: p1URL, Result: "ok"}}}
}

// Tests 4, 5 and 6, on the data saved.
func TestSessionPages_GivenText(t *testing.T) {
	now := time.Now()
	cs, text := givenCache(t, now.Add(-time.Hour))
	given := func(n int) PageRead {
		return PageRead{N: 1, URL: p1URL, GivenBytes: n, GivenSHA256: textSHA256(text[:n]), Partial: n < len(text)}
	}
	cases := []struct {
		name    string
		history []storage.TurnMessage
		counts  int // bytes that count as seen
		changed int
	}{
		// (4) whole, the same copy
		{"whole", []storage.TurnMessage{answerAt(t, now, readP1(given(len(text))))}, len(text), 0},
		// (5) read for 10,000 bytes in one turn and 40,000 in another: 40,000, in either order
		{"longest", []storage.TurnMessage{answerAt(t, now, readP1(given(10000))), answerAt(t, now, readP1(given(40000)))}, 40000, 0},
		{"longest, other order", []storage.TurnMessage{answerAt(t, now, readP1(given(40000))), answerAt(t, now, readP1(given(10000)))}, 40000, 0},
		// a record that does not match, another that does: the one that does
		{"one matches", []storage.TurnMessage{answerAt(t, now, readP1(PageRead{URL: p1URL, GivenBytes: 30000, GivenSHA256: textSHA256("altro")})),
			answerAt(t, now, readP1(given(10000)))}, 10000, 0},
		{"none matches", []storage.TurnMessage{answerAt(t, now, readP1(PageRead{URL: p1URL, GivenBytes: 60000, GivenSHA256: textSHA256(text)}))}, 0, 1},
		// (6) saved 3/12 to 0.4.4, without the new fields: whole if not newer than the
		// answer and not partial
		{"old, copy older", []storage.TurnMessage{answerAt(t, now, readP1(PageRead{N: 1, URL: p1URL}))}, len(text), 0},
		{"old, copy newer", []storage.TurnMessage{answerAt(t, now.Add(-2*time.Hour), readP1(PageRead{N: 1, URL: p1URL}))}, 0, 1},
		{"old, partial", []storage.TurnMessage{answerAt(t, now, readP1(PageRead{N: 1, URL: p1URL, Partial: true}))}, 0, 0},
		// (6) saved before 3/12, no data per page: with pages cut none counts
		{"before 3/12, cut", []storage.TurnMessage{answerAt(t, now, &LoopStats{PagesRead: 1, PagesPartial: 1, CallsDetail: readP1().CallsDetail})}, 0, 0},
		{"before 3/12, none cut", []storage.TurnMessage{answerAt(t, now, &LoopStats{PagesRead: 1, CallsDetail: readP1().CallsDetail})}, len(text), 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pages, gone, changed := sessionPages(tc.history, cs)
			if len(pages) != 1 || gone != 0 {
				t.Fatalf("pages %d, gone %d: the page is listed", len(pages), gone)
			}
			if len(pages[0].Text) != tc.counts || pages[0].Text != text[:tc.counts] || changed != tc.changed {
				t.Errorf("counts %d bytes, changed %d; want %d, %d", len(pages[0].Text), changed, tc.counts, tc.changed)
			}
		})
	}
}
