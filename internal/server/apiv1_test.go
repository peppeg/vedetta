package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"vedetta/config"
	"vedetta/internal/agent"
	"vedetta/internal/llm"
	"vedetta/internal/reader"
	"vedetta/internal/storage"
)

// closedReader opens no page, as when every site refuses.
type closedReader struct{}

func (closedReader) Name() string { return "closed" }
func (closedReader) Read(context.Context, string) (*reader.Document, error) {
	return nil, errors.New("refused")
}

// fakeModel is an OpenAI-like service: it lists its model at once, and answers a
// chat only when the gate is open (closed: like a model still thinking).
type fakeModel struct {
	srv     *httptest.Server
	mu      sync.Mutex
	gate    chan struct{}
	open    bool
	answer  string
	started int // chat requests received
}

func newFakeModel(t *testing.T, open bool) *fakeModel {
	t.Helper()
	m := &fakeModel{gate: make(chan struct{}), answer: "The answer is [the page](https://example.org/a)."}
	if open {
		m.release()
	}
	m.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/models") {
			_, _ = w.Write([]byte(`{"data":[{"id":"test-model"}]}`))
			return
		}
		m.mu.Lock()
		m.started++
		gate := m.gate
		m.mu.Unlock()
		select {
		case <-gate:
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		chunk, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"content": m.answer}}}})
		_, _ = fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", chunk)
	}))
	t.Cleanup(m.srv.Close)
	t.Cleanup(m.release)
	return m
}

func (m *fakeModel) release() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.open {
		m.open = true
		close(m.gate)
	}
}

func (m *fakeModel) chats() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.started
}

func newAPIHandlers(t *testing.T, llmURL string) (*Handlers, *storage.Storage) {
	t.Helper()
	store, err := storage.NewStorage(filepath.Join(t.TempDir(), "api.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	engine := agent.NewEngine(&dummySearchProvider{}, closedReader{}, llm.NewClient(llmURL, "", "test-model"), store)
	h := NewHandlers(&config.Config{Port: "3030"}, engine)
	t.Cleanup(func() { h.runs.cancelAll(5 * time.Second) })
	return h, store
}

func apiDo(h *Handlers, method, path, body string) *httptest.ResponseRecorder {
	var req *http.Request
	if body != "" {
		req = httptest.NewRequest(method, path, bytes.NewReader([]byte(body)))
	} else {
		req = httptest.NewRequest(method, path, nil)
	}
	rec := httptest.NewRecorder()
	if path == "/api/v1/research" {
		h.APIResearch(rec, req)
	} else {
		h.APIResearchItem(rec, req)
	}
	return rec
}

func apiStart(t *testing.T, h *Handlers, body string) apiStartResponse {
	t.Helper()
	rec := apiDo(h, http.MethodPost, "/api/v1/research", body)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("start: %d %s", rec.Code, rec.Body.String())
	}
	var resp apiStartResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if got := rec.Header().Get("Location"); got != "/api/v1/research/"+resp.ID+"?request_id="+resp.RequestID || resp.RequestID == "" {
		t.Errorf("Location = %q", got)
	}
	return resp
}

func apiRead(t *testing.T, h *Handlers, path string) apiResearch {
	t.Helper()
	rec := apiDo(h, http.MethodGet, path, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s: %d %s", path, rec.Code, rec.Body.String())
	}
	var v apiResearch
	if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func waitStatus(t *testing.T, h *Handlers, id, want string) apiResearch {
	t.Helper()
	var v apiResearch
	waitFor(t, id+" to be "+want, func() bool {
		v = apiRead(t, h, "/api/v1/research/"+id)
		return v.Status == want
	})
	return v
}

// Start, go away, come back: the answer and the notes apart, the checks as data,
// and the research on the page of the API's researches.
func TestAPIv1_StartAndResult(t *testing.T) {
	m := newFakeModel(t, true)
	h, store := newAPIHandlers(t, m.srv.URL)

	start := apiStart(t, h, `{"question":"What is the answer?"}`)
	if start.ID == "" || start.Turn != 1 || start.Status != "running" || start.QueuePosition != 0 {
		t.Fatalf("start = %+v", start)
	}
	v := waitStatus(t, h, start.ID, "done")
	if v.Question != "What is the answer?" || v.Origin != "api" || v.Turn != 1 || v.Turns != 1 || v.Error != nil {
		t.Fatalf("view = %+v", v)
	}
	if v.CreatedAt == nil || v.StartedAt == nil || v.FinishedAt == nil {
		t.Fatalf("times: created %v started %v finished %v", v.CreatedAt, v.StartedAt, v.FinishedAt)
	}
	// One zone for every time, the machine's, as read_at.
	body := apiDo(h, http.MethodGet, "/api/v1/research/"+start.ID, "").Body.String()
	_, offset := time.Now().Zone()
	if offset != 0 && strings.Contains(body, `Z"`) {
		t.Errorf("a time in UTC: %s", body)
	}
	r := v.Result
	if r == nil {
		t.Fatal("no result")
	}
	if !strings.Contains(r.Answer, "The answer is") || strings.Contains(r.Answer, agent.NotesMarker) {
		t.Errorf("answer = %q", r.Answer)
	}
	if r.Model != "test-model" || r.Language != "en" || r.Details != "" {
		t.Errorf("model %q language %q details %q", r.Model, r.Language, r.Details)
	}
	if r.PagesRead == nil || r.PagesUnreadable == nil || r.Checks.NumbersMissing == nil || r.Search.EnginesSilent == nil {
		t.Errorf("lists must be [] and not null: %+v", r)
	}
	// The link leads to a page nobody found or read, and it does not open: Vedetta
	// takes it out of the answer (the states are tested in the agent).
	if r.Links == nil || len(r.Links) != 0 || strings.Contains(r.Answer, "example.org") {
		t.Errorf("links = %+v, answer %q", r.Links, r.Answer)
	}

	list, err := store.FindSessions(storage.SessionQuery{})
	if err != nil || len(list) != 1 || list[0].Origin != storage.OriginAPI {
		t.Fatalf("Library: %+v %v", list, err)
	}
	// Not in the page's Recent and Library: on the page of the API's researches.
	for query, want := range map[string]int{"?days=8&origin=page": 0, "?all=1&origin=page": 0, "?all=1&origin=api": 1, "?origin=api&limit=1": 1} {
		rec := httptest.NewRecorder()
		h.ListSessions(rec, httptest.NewRequest(http.MethodGet, "/api/sessions"+query, nil))
		var got []map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || len(got) != want {
			t.Errorf("%s: %s", query, rec.Body.String())
		}
	}
	if !json.Valid(apiDo(h, http.MethodGet, "/api/v1/research/"+start.ID, "").Body.Bytes()) {
		t.Fatal("not JSON")
	}
}

// One research at a time; at most apiQueueMax waiting; the page never waits.
func TestAPIv1_Queue(t *testing.T) {
	m := newFakeModel(t, false)
	h, _ := newAPIHandlers(t, m.srv.URL)

	first := apiStart(t, h, `{"question":"first"}`)
	if first.Status != "running" {
		t.Fatalf("first = %+v", first)
	}
	var waiting []apiStartResponse
	for i := 0; i < apiQueueMax; i++ {
		s := apiStart(t, h, fmt.Sprintf(`{"question":"waiting %d"}`, i))
		if s.Status != "queued" || s.QueuePosition != i+1 {
			t.Fatalf("waiting %d = %+v", i, s)
		}
		waiting = append(waiting, s)
	}
	rec := apiDo(h, http.MethodPost, "/api/v1/research", `{"question":"one too many"}`)
	if rec.Code != http.StatusTooManyRequests || !strings.Contains(rec.Body.String(), `"queue_full"`) || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("full queue: %d %s", rec.Code, rec.Body.String())
	}
	v := apiRead(t, h, "/api/v1/research/"+waiting[1].ID)
	if v.Status != "queued" || v.QueuePosition != 2 || v.Result != nil {
		t.Fatalf("waiting view = %+v", v)
	}
	waitFor(t, "the first to ask the model", func() bool { return m.chats() >= 1 })
	if got := m.chats(); got != 1 {
		t.Fatalf("%d researches asked the model together", got)
	}
	run := apiRead(t, h, "/api/v1/research/"+first.ID)
	if run.Status != "running" || run.Progress == nil || run.Progress.Phase == "" {
		t.Fatalf("running view = %+v", run)
	}

	// A search from the page starts now, next to the API's.
	body, _ := json.Marshal(map[string]any{"query": "from the page"})
	pageGone := make(chan struct{})
	go func() {
		h.Search(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/api/search", bytes.NewReader(body)))
		close(pageGone)
	}()
	waitFor(t, "the page's search to ask the model", func() bool { return m.chats() >= 2 })

	m.release()
	for _, s := range append([]apiStartResponse{first}, waiting...) {
		waitStatus(t, h, s.ID, "done")
	}
	<-pageGone
	if s := apiStart(t, h, `{"question":"after"}`); s.Status != "running" {
		t.Fatalf("empty queue: %+v", s)
	}
}

// D5: the model does not answer: 503 at once, and no research is left behind.
func TestAPIv1_ModelUnreachable(t *testing.T) {
	down := httptest.NewServer(http.NotFoundHandler())
	url := down.URL
	down.Close()
	h, store := newAPIHandlers(t, url)
	began := time.Now()
	rec := apiDo(h, http.MethodPost, "/api/v1/research", `{"question":"anyone there?"}`)
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), `"model_unreachable"`) {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	if d := time.Since(began); d > apiProbeTimeout+time.Second {
		t.Errorf("took %v", d)
	}
	if list, _ := store.FindSessions(storage.SessionQuery{}); len(list) != 0 {
		t.Errorf("a session was left: %+v", list)
	}
}

func TestAPIv1_Stop(t *testing.T) {
	m := newFakeModel(t, false)
	h, _ := newAPIHandlers(t, m.srv.URL)
	running := apiStart(t, h, `{"question":"long one"}`)
	queued := apiStart(t, h, `{"question":"never mind"}`)

	// The one waiting leaves the queue and never runs.
	rec := apiDo(h, http.MethodPost, "/api/v1/research/"+queued.ID+"/stop", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("stop queued: %d %s", rec.Code, rec.Body.String())
	}
	if v := apiRead(t, h, "/api/v1/research/"+queued.ID); v.Status != "stopped" || v.Result != nil {
		t.Fatalf("stopped in the queue = %+v", v)
	}

	waitFor(t, "the model to be asked", func() bool { return m.chats() >= 1 })
	rec = apiDo(h, http.MethodPost, "/api/v1/research/"+running.ID+"/stop", "")
	if rec.Code != http.StatusAccepted {
		t.Fatalf("stop running: %d %s", rec.Code, rec.Body.String())
	}
	waitStatus(t, h, running.ID, "stopped")
	if rec := apiDo(h, http.MethodPost, "/api/v1/research/"+running.ID+"/stop", ""); rec.Code != http.StatusConflict {
		t.Fatalf("stop again: %d", rec.Code)
	}
	if got := m.chats(); got != 1 {
		t.Errorf("the stopped research in the queue ran: %d chats", got)
	}
}

// A session with no answer that nobody works on: Vedetta was restarted.
func TestAPIv1_Interrupted(t *testing.T) {
	h, store := newAPIHandlers(t, "http://127.0.0.1:9")
	sess, err := store.CreateSessionFrom("asked before the restart", "deep", storage.OriginAPI)
	if err != nil {
		t.Fatal(err)
	}
	v := apiRead(t, h, "/api/v1/research/"+sess.ID)
	if v.Status != "interrupted" || v.Question != "asked before the restart" || v.Turn != 1 || v.Turns != 0 {
		t.Fatalf("view = %+v", v)
	}
	if rec := apiDo(h, http.MethodGet, "/api/v1/research/"+sess.ID+"?turn=3", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("turn 3: %d", rec.Code)
	}
}

// An answer saved before 3/12/2026: what is known is given, the rest says so.
func TestAPIv1_OldAnswer(t *testing.T) {
	h, store := newAPIHandlers(t, "http://127.0.0.1:9")
	sess, _ := store.CreateSession("old", "deep")
	meta := `{"v":7,"provenance":"researched","partial":false,"search_queries":3,"unresponsive_engines":[{"engine":"Ecosia","count":2,"reason":"timeout"}],` +
		`"loop":{"pages_read":2,"numbers_checked":4,"numbers_missing":[{"sentence":"It costs 12 euro.","missing":["12"]}],"quotes":"done",` +
		`"quote_items":[{"sentence":"a","state":"found"},{"sentence":"b","state":"not_found"}]}}`
	if err := store.AddMessage(storage.TurnMessage{SessionID: sess.ID, Role: "assistant", Query: "old question",
		Content: "Old answer.\n\n" + agent.NotesMarker + "\n\n*Notes.*", Meta: json.RawMessage(meta)}); err != nil {
		t.Fatal(err)
	}
	v := apiRead(t, h, "/api/v1/research/"+sess.ID)
	r := v.Result
	if v.Status != "done" || v.Origin != "page" || r == nil {
		t.Fatalf("view = %+v", v)
	}
	if r.Answer != "Old answer." || r.Notes != "*Notes.*" || r.Details != "not_saved" || r.Provenance != "researched" {
		t.Errorf("result = %+v", r)
	}
	if len(r.PagesRead) != 0 || len(r.Links) != 0 || r.Search.Queries != 3 || len(r.Search.EnginesSilent) != 1 {
		t.Errorf("pages %v links %v search %+v", r.PagesRead, r.Links, r.Search)
	}
	c := r.Checks
	if c.NumbersChecked != 4 || len(c.NumbersMissing) != 1 || c.NumbersMissing[0].Numbers[0] != "12" || c.Sentences != 2 || c.SentencesQuoted != 1 {
		t.Errorf("checks = %+v", c)
	}
}

// A quote turn that did not finish: its sentences are given, and how many were not checked.
func TestAPIv1_QuotesPartial(t *testing.T) {
	h, store := newAPIHandlers(t, "http://127.0.0.1:9")
	sess, _ := store.CreateSession("slow", "deep")
	meta := `{"v":7,"provenance":"researched","loop":{"pages_read":1,"quotes":"partial","quote_stopped":"time",` +
		`"quote_items":[{"sentence":"a","state":"found"},{"sentence":"b","state":"none"},{"sentence":"c","state":"unasked"},{"sentence":"d","state":"unasked"}]}}`
	if err := store.AddMessage(storage.TurnMessage{SessionID: sess.ID, Role: "assistant", Query: "q", Content: "Answer.", Meta: json.RawMessage(meta)}); err != nil {
		t.Fatal(err)
	}
	c := apiRead(t, h, "/api/v1/research/"+sess.ID).Result.Checks
	if c.Quotes != "partial" || c.Sentences != 4 || c.SentencesQuoted != 1 || c.SentencesUnchecked != 2 {
		t.Errorf("checks = %+v", c)
	}
}

func TestAPIv1_FollowUpAndDelete(t *testing.T) {
	m := newFakeModel(t, true)
	h, store := newAPIHandlers(t, m.srv.URL)
	first := apiStart(t, h, `{"question":"first question","language":"it"}`)
	waitStatus(t, h, first.ID, "done")

	second := apiStart(t, h, fmt.Sprintf(`{"question":"and then?","follow_up_of":%q}`, first.ID))
	if second.ID != first.ID || second.Turn != 2 {
		t.Fatalf("follow-up = %+v", second)
	}
	if rec := apiDo(h, http.MethodPost, "/api/v1/research", fmt.Sprintf(`{"question":"a third","follow_up_of":%q}`, first.ID)); rec.Code != http.StatusConflict && rec.Code != http.StatusAccepted {
		t.Fatalf("while busy: %d", rec.Code)
	}
	waitFor(t, "two answers", func() bool {
		v := apiRead(t, h, "/api/v1/research/"+first.ID)
		return v.Turns >= 2 && v.Status == "done"
	})
	if v := apiRead(t, h, "/api/v1/research/"+first.ID+"?turn=1"); v.Question != "first question" || v.Result.Language != "it" {
		t.Fatalf("turn 1 = %+v", v)
	}
	if v := apiRead(t, h, "/api/v1/research/"+first.ID+"?turn=2"); v.Question != "and then?" || v.Status != "done" {
		t.Fatalf("turn 2 = %+v", v)
	}

	if rec := apiDo(h, http.MethodDelete, "/api/v1/research/"+first.ID, ""); rec.Code != http.StatusOK {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body.String())
	}
	if rec := apiDo(h, http.MethodGet, "/api/v1/research/"+first.ID, ""); rec.Code != http.StatusNotFound {
		t.Fatalf("after delete: %d", rec.Code)
	}
	if d, _ := store.GetSession(first.ID); d != nil {
		t.Fatal("the session is still there")
	}
	if rec := apiDo(h, http.MethodPost, "/api/v1/research", `{"question":"x","follow_up_of":"no-such-id"}`); rec.Code != http.StatusNotFound {
		t.Fatalf("follow-up of nothing: %d", rec.Code)
	}
}

func TestAPIv1_BadRequests(t *testing.T) {
	m := newFakeModel(t, true)
	h, _ := newAPIHandlers(t, m.srv.URL)
	for name, c := range map[string]struct {
		method, path, body string
		code               int
		errCode            string
	}{
		"not json":         {"POST", "/api/v1/research", `{`, 400, "invalid_request"},
		"unknown field":    {"POST", "/api/v1/research", `{"question":"q","model":"x"}`, 400, "invalid_request"},
		"empty question":   {"POST", "/api/v1/research", `{"question":"  "}`, 400, "question_required"},
		"bad language":     {"POST", "/api/v1/research", `{"question":"q","language":"xx"}`, 400, "language_unsupported"},
		"GET to start":     {"GET", "/api/v1/research", ``, 405, "method_not_allowed"},
		"unknown id":       {"GET", "/api/v1/research/nope", ``, 404, "not_found"},
		"bad turn":         {"GET", "/api/v1/research/nope?turn=0", ``, 404, "not_found"},
		"stop with GET":    {"GET", "/api/v1/research/nope/stop", ``, 405, "method_not_allowed"},
		"unknown address":  {"GET", "/api/v1/research/nope/what", ``, 404, "not_found"},
		"events of nobody": {"GET", "/api/v1/research/nope/events", ``, 404, "not_running"},
		"delete unknown":   {"DELETE", "/api/v1/research/nope", ``, 404, "not_found"},
	} {
		rec := apiDo(h, c.method, c.path, c.body)
		var body struct {
			Error apiError `json:"error"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
		if rec.Code != c.code || body.Error.Code != c.errCode {
			t.Errorf("%s: %d %s, want %d %s", name, rec.Code, rec.Body.String(), c.code, c.errCode)
		}
	}
}

// D7: the access code of the page holds for the API, with the API's shape of error.
func TestAPIv1_AccessCode(t *testing.T) {
	h := guardedServer(t, func(c *config.Config) { c.AccessCode = "casa-mia" })
	rec := call(h, "POST", "/api/v1/research", `{"question":"q"}`, nil)
	if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), `"access_code_required"`) {
		t.Fatalf("without the code: %d %s", rec.Code, rec.Body.String())
	}
	// With the code the request gets through (this server keeps no researches).
	rec = call(h, "POST", "/api/v1/research", `{"question":"q"}`, map[string]string{"Authorization": "Bearer casa-mia"})
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), `"storage_off"`) {
		t.Fatalf("with the code: %d %s", rec.Code, rec.Body.String())
	}
	rec = call(h, "GET", "/api/v1/research/x", "", map[string]string{"X-Vedetta-Token": "casa-mia"})
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("token header: %d %s", rec.Code, rec.Body.String())
	}
	// Another site cannot start one from a browser.
	rec = call(guardedServer(t, nil), "POST", "/api/v1/research", `{"question":"q"}`, map[string]string{"Origin": "https://evil.example"})
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), `"other_site"`) {
		t.Fatalf("other site: %d %s", rec.Code, rec.Body.String())
	}
}

// Spec 0.4.4 R03, test 5: through the API, the link to a page taken out has the
// state of the link check, as on the page, and the page is in pages_removed.
func TestAPIv1_RemovedPageLink(t *testing.T) {
	const read, out = "https://a.test/read", "https://a.test/taken-out"
	meta, _ := json.Marshal(agent.AnswerMeta{Loop: &agent.LoopStats{
		PagesRead: 1, PagesRemoved: 1,
		Pages:        []agent.PageRead{{N: 1, URL: read}},
		RemovedPages: []agent.PageRead{{URL: out}},
		LinkStates:   map[string]string{out: "checked"},
	}})
	res := apiResultOf(storage.TurnMessage{Content: "From [one](" + read + ") and [two](" + out + ").", Meta: meta})
	want := []agent.ResearchLink{{URL: read, State: "read"}, {URL: out, State: "checked"}}
	if len(res.Links) != 2 || res.Links[0] != want[0] || res.Links[1] != want[1] {
		t.Errorf("links = %+v, want %+v", res.Links, want)
	}
	if len(res.PagesRemoved) != 1 || res.PagesRemoved[0].URL != out || len(res.PagesRead) != 1 {
		t.Errorf("pages read %+v, removed %+v", res.PagesRead, res.PagesRemoved)
	}
}
