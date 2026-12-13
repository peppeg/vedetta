package server

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"vedetta/internal/agent"
	"vedetta/internal/storage"
)

// Spec 0.4.4, R06: each request accepted has its own identity.

// echoModel answers the last question ("Q: …") with "Answer to …"; a question with
// "think-only" gets reasoning and no text; one with "hold" waits for release.
type echoModel struct {
	srv  *httptest.Server
	mu   sync.Mutex
	gate chan struct{}
	open bool
	asks []string
}

func newEchoModel(t *testing.T) *echoModel {
	t.Helper()
	m := &echoModel{gate: make(chan struct{})}
	m.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/models") {
			_, _ = w.Write([]byte(`{"data":[{"id":"test-model"}]}`))
			return
		}
		body, _ := io.ReadAll(r.Body)
		var req struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.Unmarshal(body, &req)
		question := ""
		for _, msg := range req.Messages {
			if i := strings.Index(msg.Content, "Q: "); msg.Role == "user" && i >= 0 {
				question = msg.Content[i+3:]
			}
		}
		m.mu.Lock()
		m.asks = append(m.asks, question)
		gate := m.gate
		m.mu.Unlock()
		if strings.Contains(question, "hold") {
			select {
			case <-gate:
			case <-r.Context().Done():
				return
			}
		}
		delta := map[string]any{"content": "Answer to " + question + "."}
		if strings.Contains(question, "think-only") {
			delta = map[string]any{"reasoning_content": "Thinking."}
		}
		chunk, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"delta": delta, "finish_reason": "stop"}}})
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", chunk)
	}))
	t.Cleanup(m.srv.Close)
	t.Cleanup(m.release)
	return m
}

func (m *echoModel) release() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.open {
		m.open = true
		close(m.gate)
	}
}

func (m *echoModel) asked(q string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, a := range m.asks {
		if strings.Contains(a, q) {
			n++
		}
	}
	return n
}

func refuseRowsOf(t *testing.T, path, marker string) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(fmt.Sprintf(`CREATE TRIGGER refuse BEFORE INSERT ON messages WHEN NEW.query LIKE '%%%s%%' BEGIN SELECT RAISE(ABORT, 'the disk is full'); END;`, marker)); err != nil {
		t.Fatal(err)
	}
}

func followUp(t *testing.T, h *Handlers, id, question string) apiStartResponse {
	t.Helper()
	return apiStart(t, h, fmt.Sprintf(`{"question":%q,"follow_up_of":%q}`, question, id))
}

func readRequest(t *testing.T, h *Handlers, id, rid string) apiResearch {
	t.Helper()
	return apiRead(t, h, "/api/v1/research/"+id+"?request_id="+rid)
}

func waitRequest(t *testing.T, h *Handlers, id, rid, status string) apiResearch {
	t.Helper()
	var v apiResearch
	waitFor(t, rid+" to be "+status, func() bool {
		v = readRequest(t, h, id, rid)
		return v.Status == status
	})
	return v
}

// Test 1: A done, B over with the save refused, C done: B's request gives B's
// answer from memory after C, never C's.
func TestAPIv1_RequestFoundAfterOthers(t *testing.T) {
	m := newEchoModel(t)
	path := filepath.Join(t.TempDir(), "api.db")
	h, _ := apiHandlersOn(t, m.srv.URL, path)
	refuseRowsOf(t, path, "refuse-me")

	a := apiStart(t, h, `{"question":"Q: alpha"}`)
	waitRequest(t, h, a.ID, a.RequestID, "done")
	b := followUp(t, h, a.ID, "Q: beta refuse-me")
	waitRequest(t, h, a.ID, b.RequestID, "done")
	c := followUp(t, h, a.ID, "Q: gamma")
	vc := waitRequest(t, h, a.ID, c.RequestID, "done")

	vb := readRequest(t, h, a.ID, b.RequestID)
	if vb.Error == nil || vb.Error.Code != "not_saved" || vb.Result == nil || !strings.Contains(vb.Result.Answer, "beta") || vb.RequestID != b.RequestID {
		t.Fatalf("B after C = %+v (error %+v)", vb, vb.Error)
	}
	if vc.Result == nil || !strings.Contains(vc.Result.Answer, "gamma") || vc.RequestID != c.RequestID {
		t.Fatalf("C = %+v", vc)
	}
	// B left no row: C takes its number, as the guide says.
	if b.Turn != 2 || c.Turn != 2 || vc.Turn != 2 {
		t.Errorf("turns: B %d, C %d (read %d)", b.Turn, c.Turn, vc.Turn)
	}
	if a.RequestID == b.RequestID || b.RequestID == c.RequestID || a.RequestID == c.RequestID {
		t.Error("two requests share an id")
	}
}

// Test 2: A done, B failed without text, C done: B gives its outcome by request,
// from memory and, after a restart, from its row.
func TestAPIv1_FailedRequestAfterRestart(t *testing.T) {
	m := newEchoModel(t)
	h, _ := apiHandlersOn(t, m.srv.URL, filepath.Join(t.TempDir(), "api.db"))
	a := apiStart(t, h, `{"question":"Q: alpha"}`)
	waitRequest(t, h, a.ID, a.RequestID, "done")
	b := followUp(t, h, a.ID, "Q: beta think-only")
	waitRequest(t, h, a.ID, b.RequestID, "failed")
	c := followUp(t, h, a.ID, "Q: gamma")
	waitRequest(t, h, a.ID, c.RequestID, "done")
	if c.Turn != 3 {
		t.Errorf("C turn = %d, want 3: the failed B keeps its place", c.Turn)
	}
	for name, hh := range map[string]*Handlers{"in memory": h, "after a restart": restarted(t, h)} {
		vb := readRequest(t, hh, a.ID, b.RequestID)
		if vb.Status != "failed" || vb.Turn != 2 || vb.Error == nil || vb.Error.Code != "research_failed" || vb.Question != "Q: beta think-only" {
			t.Errorf("%s: B = %+v (error %+v)", name, vb, vb.Error)
		}
		if v := apiRead(t, hh, "/api/v1/research/"+a.ID+"?turn=2"); v.RequestID != b.RequestID || v.Status != "failed" {
			t.Errorf("%s: turn 2 = %+v", name, v)
		}
	}
}

// Test 3: Vedetta restarted while B ran after A: B is no longer known, and the
// conversation alone gives A, with A's request.
func TestAPIv1_RestartDuringFollowUp(t *testing.T) {
	m := newEchoModel(t)
	h, _ := apiHandlersOn(t, m.srv.URL, filepath.Join(t.TempDir(), "api.db"))
	a := apiStart(t, h, `{"question":"Q: alpha"}`)
	waitRequest(t, h, a.ID, a.RequestID, "done")
	b := followUp(t, h, a.ID, "Q: beta hold")
	waitRequest(t, h, a.ID, b.RequestID, "running")

	nh := restarted(t, h)
	rec := apiDo(nh, http.MethodGet, "/api/v1/research/"+a.ID+"?request_id="+b.RequestID, "")
	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), `"request_unknown"`) {
		t.Fatalf("B after the restart: %d %s", rec.Code, rec.Body.String())
	}
	v := apiRead(t, nh, "/api/v1/research/"+a.ID)
	if v.Status != "done" || v.Turn != 1 || v.RequestID != a.RequestID || v.RequestID == b.RequestID {
		t.Fatalf("the conversation after the restart = %+v", v)
	}
}

// Test 4: a request stopped in the queue leaves a stopped row; the next question
// counts it.
func TestAPIv1_StopInQueueSaves(t *testing.T) {
	m := newEchoModel(t)
	h, _ := apiHandlersOn(t, m.srv.URL, filepath.Join(t.TempDir(), "api.db"))
	x := apiStart(t, h, `{"question":"Q: alpha"}`)
	waitRequest(t, h, x.ID, x.RequestID, "done")
	busy := apiStart(t, h, `{"question":"Q: other hold"}`)
	waitRequest(t, h, busy.ID, busy.RequestID, "running")
	queued := followUp(t, h, x.ID, "Q: never mind")
	if queued.Status != "queued" || queued.Turn != 2 {
		t.Fatalf("queued = %+v", queued)
	}
	rec := apiDo(h, http.MethodPost, "/api/v1/research/"+x.ID+"/stop", "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), queued.RequestID) {
		t.Fatalf("stop: %d %s", rec.Code, rec.Body.String())
	}
	m.release()
	waitRequest(t, h, busy.ID, busy.RequestID, "done")
	for name, hh := range map[string]*Handlers{"in memory": h, "after a restart": restarted(t, h)} {
		v := readRequest(t, hh, x.ID, queued.RequestID)
		if v.Status != "stopped" || v.Turn != 2 || v.Result != nil {
			t.Errorf("%s: stopped = %+v", name, v)
		}
	}
	if m.asked("never mind") != 0 {
		t.Error("the request stopped in the queue ran")
	}
	if next := followUp(t, h, x.ID, "Q: again"); next.Turn != 3 {
		t.Errorf("next turn = %d, want 3", next.Turn)
	}
}

// Test 5: the page and the API do not ask in the same conversation at once.
func TestAPIv1_PageAndAPIExclude(t *testing.T) {
	m := newEchoModel(t)
	h, _ := apiHandlersOn(t, m.srv.URL, filepath.Join(t.TempDir(), "api.db"))
	x := apiStart(t, h, `{"question":"Q: alpha"}`)
	waitRequest(t, h, x.ID, x.RequestID, "done")
	busy := apiStart(t, h, `{"question":"Q: other hold"}`)
	waitRequest(t, h, busy.ID, busy.RequestID, "running")
	queued := followUp(t, h, x.ID, "Q: waiting")
	if queued.Status != "queued" {
		t.Fatalf("queued = %+v", queued)
	}
	pageAsk := func(sid, q string) *httptest.ResponseRecorder {
		body, _ := json.Marshal(map[string]any{"query": q, "session_id": sid})
		rec := httptest.NewRecorder()
		h.Search(rec, httptest.NewRequest(http.MethodPost, "/api/search", bytes.NewReader(body)))
		return rec
	}
	if rec := pageAsk(x.ID, "Q: from the page"); rec.Code != http.StatusConflict {
		t.Fatalf("the page asked while the API waits: %d %s", rec.Code, rec.Body.String())
	}
	m.release()
	waitRequest(t, h, x.ID, queued.RequestID, "done")

	// The page searches on y; the API asks on y: 409.
	y := apiStart(t, h, `{"question":"Q: beta"}`)
	waitRequest(t, h, y.ID, y.RequestID, "done")
	m.mu.Lock()
	m.gate, m.open = make(chan struct{}), false
	m.mu.Unlock()
	pageDone := make(chan struct{})
	go func() { pageAsk(y.ID, "Q: page hold"); close(pageDone) }()
	waitFor(t, "the page's search to ask", func() bool { return m.asked("page hold") > 0 })
	rec := apiDo(h, http.MethodPost, "/api/v1/research", fmt.Sprintf(`{"question":"Q: api","follow_up_of":%q}`, y.ID))
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"busy"`) {
		t.Fatalf("the API asked while the page searches: %d %s", rec.Code, rec.Body.String())
	}
	m.release()
	<-pageDone
}

// Test 6: the turn of POST is the turn of the saved row; an old row without a
// request is read by turn as before.
func TestAPIv1_TurnOfPostIsTheRow(t *testing.T) {
	m := newEchoModel(t)
	h, store := apiHandlersOn(t, m.srv.URL, filepath.Join(t.TempDir(), "api.db"))
	old, _ := store.CreateSession("old", "deep")
	if err := store.AddMessage(storage.TurnMessage{SessionID: old.ID, Role: "assistant", Query: "old question", Content: "Old answer."}); err != nil {
		t.Fatal(err)
	}
	if v := apiRead(t, h, "/api/v1/research/"+old.ID+"?turn=1"); v.Status != "done" || v.RequestID != "" || v.Question != "old question" {
		t.Fatalf("old row = %+v", v)
	}
	seen := map[string]bool{}
	for i, q := range []string{"Q: one", "Q: two", "Q: three"} {
		s := followUp(t, h, old.ID, q)
		if s.Turn != i+2 || seen[s.RequestID] {
			t.Fatalf("%s = %+v", q, s)
		}
		seen[s.RequestID] = true
		waitRequest(t, h, old.ID, s.RequestID, "done")
		v := apiRead(t, h, fmt.Sprintf("/api/v1/research/%s?turn=%d", old.ID, s.Turn))
		if v.RequestID != s.RequestID || !strings.Contains(v.Result.Answer, q[3:]) {
			t.Fatalf("turn %d = %+v", s.Turn, v)
		}
	}
	if rec := apiDo(h, http.MethodGet, "/api/v1/research/"+old.ID+"?turn=1&request_id=x", ""); rec.Code != http.StatusBadRequest {
		t.Errorf("turn and request_id together: %d", rec.Code)
	}
}

// Test 7 (A1): deleting a conversation, three ways, forgets its requests: the one
// over with its answer only in memory, and the one waiting, which never starts.
func TestAPIv1_DeleteForgetsRequests(t *testing.T) {
	for _, way := range []string{"api", "page", "clear"} {
		t.Run(way, func(t *testing.T) {
			m := newEchoModel(t)
			path := filepath.Join(t.TempDir(), "api.db")
			h, _ := apiHandlersOn(t, m.srv.URL, path)
			refuseRowsOf(t, path, "refuse-me")
			x := apiStart(t, h, `{"question":"Q: alpha"}`)
			waitRequest(t, h, x.ID, x.RequestID, "done")
			unsaved := followUp(t, h, x.ID, "Q: beta refuse-me")
			waitRequest(t, h, x.ID, unsaved.RequestID, "done")
			busy := apiStart(t, h, `{"question":"Q: other hold"}`)
			waitRequest(t, h, busy.ID, busy.RequestID, "running")
			queued := followUp(t, h, x.ID, "Q: waiting")
			if queued.Status != "queued" {
				t.Fatalf("queued = %+v", queued)
			}

			switch way {
			case "api":
				if rec := apiDo(h, http.MethodDelete, "/api/v1/research/"+x.ID, ""); rec.Code != http.StatusOK {
					t.Fatalf("delete: %d", rec.Code)
				}
			case "page":
				rec := httptest.NewRecorder()
				h.SessionItem(rec, httptest.NewRequest(http.MethodDelete, "/api/sessions/"+x.ID, nil))
				if rec.Code != http.StatusOK {
					t.Fatalf("delete: %d %s", rec.Code, rec.Body.String())
				}
			case "clear":
				rec := httptest.NewRecorder()
				h.DataClearSearches(rec, httptest.NewRequest(http.MethodPost, "/api/data/clear-searches", nil))
				if rec.Code != http.StatusOK {
					t.Fatalf("clear: %d %s", rec.Code, rec.Body.String())
				}
			}
			for _, rid := range []string{unsaved.RequestID, queued.RequestID} {
				rec := apiDo(h, http.MethodGet, "/api/v1/research/"+x.ID+"?request_id="+rid, "")
				if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), `"request_unknown"`) {
					t.Errorf("request after the deletion: %d %s", rec.Code, rec.Body.String())
				}
			}
			if rec := apiDo(h, http.MethodGet, "/api/v1/research/"+x.ID, ""); rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), `"not_found"`) {
				t.Errorf("conversation after the deletion: %d %s", rec.Code, rec.Body.String())
			}
			h.api.mu.Lock()
			for _, j := range append(h.api.waiting, mapValues(h.api.jobs)...) {
				if j.id == x.ID {
					t.Errorf("the API still keeps %s of the deleted conversation", j.requestID)
				}
			}
			h.api.mu.Unlock()
			m.release()
			if way != "clear" {
				waitRequest(t, h, busy.ID, busy.RequestID, "done")
			}
			h.apiPump()
			h.runs.cancelAll(0)
			if m.asked("waiting") != 0 {
				t.Error("the request waiting in the deleted conversation ran")
			}
		})
	}
}

func mapValues(m map[string]*apiJob) []*apiJob {
	out := make([]*apiJob, 0, len(m))
	for _, j := range m {
		out = append(out, j)
	}
	return out
}

// Astra's review of 0.4.4, B2: a GET reads the archive, the search saves its row
// and ends, then the GET reads the queue. The request is over there and its row
// is not in the copy read: it is read again, and the answer is done, never failed
// or interrupted. Deterministic: the search can save only when the GET lets it.
func TestAPIv1_ReadDuringTheEnd(t *testing.T) {
	// endBetween lets the search end between the two reads, and checks that the
	// copy read first had no row of it.
	endBetween := func(t *testing.T, h *Handlers, store *storage.Storage, id string, release func(), over func() bool) {
		h.api.afterRead = func() {
			h.api.afterRead = nil
			if detail, _ := store.GetSession(id); detail == nil || len(detail.Messages) != 0 {
				t.Fatalf("the copy read first already has the row")
			}
			release()
			waitFor(t, "the search to be over", over)
		}
	}
	apiOver := func(h *Handlers, rid string) func() bool {
		return func() bool {
			h.api.mu.Lock()
			defer h.api.mu.Unlock()
			job := h.api.jobs[rid]
			return job != nil && job.phase == jobOver
		}
	}

	for _, byRequest := range []bool{true, false} {
		name := map[bool]string{true: "by request_id", false: "the latest"}[byRequest]
		t.Run(name, func(t *testing.T) {
			m := newFakeModel(t, false)
			h, store := newAPIHandlers(t, m.srv.URL)
			start := apiStart(t, h, `{"question":"the end"}`)
			waitFor(t, "the model to be asked", func() bool { return m.chats() >= 1 })
			endBetween(t, h, store, start.ID, m.release, apiOver(h, start.RequestID))
			path := "/api/v1/research/" + start.ID
			if byRequest {
				path += "?request_id=" + start.RequestID
			}
			v := apiRead(t, h, path)
			if h.api.afterRead != nil {
				t.Fatal("the GET did not pass between its two reads")
			}
			if v.Status != "done" || v.Result == nil || v.Error != nil {
				t.Fatalf("saved and over = %s, error %+v", v.Status, v.Error)
			}
		})
	}

	t.Run("a search of the page", func(t *testing.T) {
		h, store := newAPIHandlers(t, "http://127.0.0.1:9")
		sess, err := store.CreateSession("asked on the page", "deep")
		if err != nil {
			t.Fatal(err)
		}
		gate := make(chan struct{})
		run := h.runs.start("asked on the page", sess.ID, time.Minute, func(ctx context.Context, emit agent.Emitter) error {
			<-gate
			return store.AddMessage(storage.TurnMessage{SessionID: sess.ID, Role: "assistant", Query: "asked on the page",
				Content: "The answer.", Mode: "deep", Outcome: storage.OutcomeDone})
		})
		if run == nil {
			t.Fatal("the search did not start")
		}
		endBetween(t, h, store, sess.ID, func() { close(gate) }, run.isFinished)
		v := apiRead(t, h, "/api/v1/research/"+sess.ID)
		if v.Status != "done" || v.Result == nil || v.Turn != 1 {
			t.Fatalf("saved and over = %s, turn %d", v.Status, v.Turn)
		}
	})
}

// probeGate is a model whose list of models, the check a POST makes before it
// accepts a question, waits while the gate is armed: the POST stops there.
type probeGate struct {
	*echoModel
	mu      sync.Mutex
	armed   chan struct{} // closed to let the waiting check go on
	probing chan struct{} // closed when a check is waiting
}

func newProbeGate(t *testing.T) *probeGate {
	t.Helper()
	g := &probeGate{echoModel: newEchoModel(t)}
	inner := g.srv.Config.Handler
	g.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/models") {
			g.mu.Lock()
			armed, probing := g.armed, g.probing
			g.armed, g.probing = nil, nil
			g.mu.Unlock()
			if armed != nil {
				close(probing)
				<-armed
			}
		}
		inner.ServeHTTP(w, r)
	})
	return g
}

// arm makes the next check wait; it returns when that check is waiting, and the
// function that lets it go on.
func (g *probeGate) arm() (waiting <-chan struct{}, letGo func()) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.armed, g.probing = make(chan struct{}), make(chan struct{})
	armed := g.armed
	return g.probing, func() { close(armed) }
}

// deleteWay deletes conversation id as the API, the page or Settings → Data do.
func deleteWay(t *testing.T, h *Handlers, way, id string) {
	t.Helper()
	if rec := deleteRec(h, way, id); rec.Code != http.StatusOK {
		t.Fatalf("delete (%s): %d %s", way, rec.Code, rec.Body.String())
	}
}

func deleteRec(h *Handlers, way, id string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	switch way {
	case "api":
		rec = apiDo(h, http.MethodDelete, "/api/v1/research/"+id, "")
	case "page":
		h.SessionItem(rec, httptest.NewRequest(http.MethodDelete, "/api/sessions/"+id, nil))
	case "clear":
		h.DataClearSearches(rec, httptest.NewRequest(http.MethodPost, "/api/data/clear-searches", nil))
	}
	return rec
}

// keptFor lists the requests the API keeps of conversation id.
func keptFor(h *Handlers, id string) []string {
	h.api.mu.Lock()
	defer h.api.mu.Unlock()
	var out []string
	for _, j := range append(append([]*apiJob(nil), h.api.waiting...), mapValues(h.api.jobs)...) {
		if j.id == id {
			out = append(out, j.requestID)
		}
	}
	return out
}

// Astra's review of 0.4.4, R06: a deletion that ends while a follow-up is being
// accepted leaves no request of the deleted conversation. The follow-up checked
// that the conversation was there, then waits for the model check; the deletion
// ends meanwhile, three ways; the follow-up is refused, and nothing runs.
func TestAPIv1_DeleteDuringAFollowUp(t *testing.T) {
	for _, way := range []string{"api", "page", "clear"} {
		t.Run(way, func(t *testing.T) {
			g := newProbeGate(t)
			h, store := apiHandlersOn(t, g.srv.URL, filepath.Join(t.TempDir(), "api.db"))
			x := apiStart(t, h, `{"question":"Q: alpha"}`)
			waitRequest(t, h, x.ID, x.RequestID, "done")

			waiting, letGo := g.arm()
			answer := make(chan *httptest.ResponseRecorder)
			go func() {
				answer <- apiDo(h, http.MethodPost, "/api/v1/research", fmt.Sprintf(`{"question":"Q: gamma","follow_up_of":%q}`, x.ID))
			}()
			<-waiting
			deleteWay(t, h, way, x.ID)
			letGo()
			rec := <-answer

			if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), `"not_found"`) {
				t.Errorf("the follow-up of a deleted conversation: %d %s", rec.Code, rec.Body.String())
			}
			if kept := keptFor(h, x.ID); len(kept) != 0 {
				t.Errorf("the API keeps %v of the deleted conversation", kept)
			}
			h.runs.cancelAll(5 * time.Second)
			if g.asked("gamma") != 0 {
				t.Error("the follow-up of the deleted conversation ran")
			}
			if detail, _ := store.GetSession(x.ID); detail != nil {
				t.Errorf("the conversation is there again, with %d rows", len(detail.Messages))
			}
		})
	}
}

// The same for a new conversation while Settings → Data deletes them all: a new
// question accepted during the deletion is not deleted with the others, nor left
// with a request whose conversation is gone. The deletion is held while it waits
// for a search to stop.
func TestAPIv1_NewQuestionDuringClear(t *testing.T) {
	m := newEchoModel(t)
	h, store := apiHandlersOn(t, m.srv.URL, filepath.Join(t.TempDir(), "api.db"))
	other, _ := store.CreateSession("asked on the page", "deep")
	stopping, letStop := make(chan struct{}), make(chan struct{})
	run := h.runs.start("asked on the page", other.ID, time.Minute, func(ctx context.Context, emit agent.Emitter) error {
		<-ctx.Done()
		close(stopping)
		<-letStop
		return ctx.Err()
	})
	if run == nil {
		t.Fatal("the search did not start")
	}
	cleared := make(chan struct{})
	go func() {
		defer close(cleared)
		deleteWay(t, h, "clear", "")
	}()
	<-stopping // the deletion waits for the search to stop
	answer := make(chan *httptest.ResponseRecorder, 1)
	go func() { answer <- apiDo(h, http.MethodPost, "/api/v1/research", `{"question":"Q: delta"}`) }()
	var rec *httptest.ResponseRecorder
	select {
	case rec = <-answer: // accepted during the deletion (what must not be)
	case <-time.After(300 * time.Millisecond):
	}
	close(letStop)
	<-cleared
	if rec == nil {
		rec = <-answer
	}
	if rec.Code != http.StatusAccepted {
		t.Fatalf("the new question: %d %s", rec.Code, rec.Body.String())
	}
	var resp apiStartResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	if detail, _ := store.GetSession(resp.ID); detail == nil {
		t.Errorf("the new question's conversation was deleted with the others; the API keeps %v of it", keptFor(h, resp.ID))
	}
}

// And a deletion that starts just after the follow-up looked at the conversation
// for the last time: it waits for the request to be in the queue, then forgets
// it and stops it. Nothing of the conversation is left.
func TestAPIv1_DeleteJustAfterTheCheck(t *testing.T) {
	for _, way := range []string{"api", "page", "clear"} {
		t.Run(way, func(t *testing.T) {
			m := newEchoModel(t)
			h, store := apiHandlersOn(t, m.srv.URL, filepath.Join(t.TempDir(), "api.db"))
			x := apiStart(t, h, `{"question":"Q: alpha"}`)
			waitRequest(t, h, x.ID, x.RequestID, "done")

			deleted := make(chan int, 1)
			h.api.afterCheck = func() {
				h.api.afterCheck = nil
				go func() { deleted <- deleteRec(h, way, x.ID).Code }()
				time.Sleep(200 * time.Millisecond) // a deletion that could run, would end here
			}
			followUp(t, h, x.ID, "Q: gamma hold")
			if code := <-deleted; code != http.StatusOK {
				t.Fatalf("delete: %d", code)
			}
			if kept := keptFor(h, x.ID); len(kept) != 0 {
				t.Errorf("the API keeps %v of the deleted conversation", kept)
			}
			if run := h.runs.get(x.ID); run != nil && !run.isFinished() {
				t.Error("a search of the deleted conversation is still running")
			}
			if detail, _ := store.GetSession(x.ID); detail != nil {
				t.Errorf("the conversation is there again, with %d rows", len(detail.Messages))
			}
		})
	}
}

// Astra's review of 0.4.4, R06: a Stop that comes as the search ends leaves its
// outcome as the row says. The window is built by hand: the search has saved its
// answer, the queue has not yet heard that it ended.
func TestAPIv1_StopAsItEnds(t *testing.T) {
	// kept: the archive refuses the answer, which the search keeps for the API.
	setup := func(t *testing.T, hold, save, kept bool) (h *Handlers, store *storage.Storage, sid, rid string, letEnd func()) {
		h, store = apiHandlersOn(t, "http://127.0.0.1:9", filepath.Join(t.TempDir(), "api.db"))
		sess, err := store.CreateSessionFrom("asked by a program", "deep", storage.OriginAPI)
		if err != nil {
			t.Fatal(err)
		}
		sid, rid = sess.ID, "rid-stop"
		saved, gate := make(chan struct{}), make(chan struct{})
		run := h.runs.start("asked by a program", sid, time.Minute, func(ctx context.Context, emit agent.Emitter) error {
			err := errors.New("the archive refused the row")
			row := storage.TurnMessage{SessionID: sid, Role: "assistant", Query: "asked by a program",
				Content: "The answer.", Mode: "deep", Outcome: storage.OutcomeDone, RequestID: rid}
			if save {
				err = store.AddMessage(row)
			}
			if kept {
				err = emit(agent.Event{Type: agent.EventDone, Data: map[string]interface{}{"saved": false, agent.DoneUnsaved: &row}})
			}
			close(saved)
			if hold {
				<-gate // saved, not yet ended: the Stop finds it running
			}
			return err
		})
		if run == nil {
			t.Fatal("the search did not start")
		}
		<-saved
		if !hold {
			waitFor(t, "the search to end", run.isFinished)
		}
		job := &apiJob{id: sid, requestID: rid, seq: 1, question: "asked by a program", created: time.Now(), turn: 1,
			run: run, started: time.Now(), phase: jobRunning}
		h.api.mu.Lock()
		h.api.jobs = map[string]*apiJob{rid: job}
		h.api.active = job
		h.api.mu.Unlock()
		letEnd = func() { // what the queue does when it hears the end
			if hold {
				close(gate)
				waitFor(t, "the search to end", run.isFinished)
			}
			h.api.mu.Lock()
			job.progress, job.runFailure, _ = run.state()
			job.unsaved = run.unsavedRow()
			job.ended, job.phase, job.run = time.Now(), jobOver, nil
			h.api.mu.Unlock()
		}
		return h, store, sid, rid, letEnd
	}

	t.Run("refused", func(t *testing.T) {
		h, _, sid, rid, letEnd := setup(t, false, true, false)
		if rec := apiDo(h, http.MethodPost, "/api/v1/research/"+sid+"/stop", ""); rec.Code != http.StatusConflict {
			t.Fatalf("stop of a search that ended: %d %s", rec.Code, rec.Body.String())
		}
		letEnd()
		if v := readRequest(t, h, sid, rid); v.Status != "done" || v.Result == nil {
			t.Errorf("after a Stop refused = %s, want done", v.Status)
		}
	})

	t.Run("too late", func(t *testing.T) {
		h, _, sid, rid, letEnd := setup(t, true, true, false)
		if rec := apiDo(h, http.MethodPost, "/api/v1/research/"+sid+"/stop", ""); rec.Code != http.StatusAccepted {
			t.Fatalf("stop of a search still running: %d %s", rec.Code, rec.Body.String())
		}
		letEnd()
		if v := readRequest(t, h, sid, rid); v.Status != "done" || v.Result == nil {
			t.Errorf("after a Stop that came after the answer was saved = %s, want done: the row says how it ended", v.Status)
		}
	})

	t.Run("refused, no row", func(t *testing.T) {
		h, _, sid, rid, letEnd := setup(t, false, false, false)
		if rec := apiDo(h, http.MethodPost, "/api/v1/research/"+sid+"/stop", ""); rec.Code != http.StatusConflict {
			t.Fatalf("stop of a search that ended: %d %s", rec.Code, rec.Body.String())
		}
		letEnd()
		if v := readRequest(t, h, sid, rid); v.Status != "failed" {
			t.Errorf("a search that failed, after a Stop refused = %s, want failed", v.Status)
		}
	})

	t.Run("too late, the answer kept", func(t *testing.T) {
		h, _, sid, rid, letEnd := setup(t, true, false, true)
		if rec := apiDo(h, http.MethodPost, "/api/v1/research/"+sid+"/stop", ""); rec.Code != http.StatusAccepted {
			t.Fatalf("stop of a search still running: %d %s", rec.Code, rec.Body.String())
		}
		letEnd()
		v := readRequest(t, h, sid, rid)
		if v.Status != "done" || v.Result == nil || v.Error == nil || v.Error.Code != "not_saved" {
			t.Errorf("an answer kept in memory, after a Stop too late = %s %+v, want done, not_saved", v.Status, v.Error)
		}
	})
}
