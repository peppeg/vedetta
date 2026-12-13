package agent

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"vedetta/internal/llm"
	"vedetta/internal/storage"
)

// Spec 0.4.4, R05: saving before saying "done".

// turnSaveRig is an engine on a real archive and a scripted model.
type turnSaveRig struct {
	store  *storage.Storage
	path   string
	engine *Engine
	model  *scriptedLLM
}

func newTurnSaveRig(t *testing.T, turns ...string) *turnSaveRig {
	t.Helper()
	llm.ForgetLimits()
	s := &scriptedLLM{turns: turns, models: halogenTestModels}
	srv := httptest.NewServer(http.HandlerFunc(s.handler))
	t.Cleanup(srv.Close)
	path := filepath.Join(t.TempDir(), "v.db")
	store, err := storage.NewStorage(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	sp, rd := komodoTools()
	e := NewEngine(sp, rd, llm.NewClient(srv.URL, "", "m"), store)
	e.SetDeepLoopMaxCalls(10)
	return &turnSaveRig{store: store, path: path, engine: e, model: s}
}

// refuseWrites makes the archive refuse every new row, as a full disk would.
func (r *turnSaveRig) refuseWrites(t *testing.T) {
	t.Helper()
	db, err := sql.Open("sqlite", r.path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TRIGGER refuse BEFORE INSERT ON messages BEGIN SELECT RAISE(ABORT, 'the disk is full'); END;`); err != nil {
		t.Fatal(err)
	}
}

type seenEvents struct {
	mu     sync.Mutex
	events []Event
	sid    string
}

func (r *turnSaveRig) ask(t *testing.T, ctx context.Context, sid, query string, onEvent func(Event)) (*seenEvents, error) {
	t.Helper()
	seen := &seenEvents{sid: sid}
	err := r.engine.ExecuteDeepPath(ctx, SearchParams{SessionID: sid, Query: query, Mode: "deep", AnswerLanguage: "it", RequestID: "req-" + query[:3]},
		func(ev Event) error {
			seen.mu.Lock()
			seen.events = append(seen.events, ev)
			if ev.Type == EventSession {
				seen.sid = ev.Data.(map[string]string)["session_id"]
			}
			seen.mu.Unlock()
			if onEvent != nil {
				onEvent(ev)
			}
			return nil
		})
	return seen, err
}

func (r *turnSaveRig) rows(t *testing.T, sid string) []storage.TurnMessage {
	t.Helper()
	detail, err := r.store.GetSession(sid)
	if err != nil || detail == nil {
		t.Fatalf("session %s: %v", sid, err)
	}
	return detail.Messages
}

func reasoningTurn(text string) string {
	b, _ := json.Marshal(text)
	return `{"choices":[{"delta":{"reasoning_content":` + string(b) + `},"finish_reason":"stop"}]}`
}

// Tests 1 and 4: the row exists when "done" goes out; when the archive refuses it,
// "done" says so, the reader is warned first, and the row goes with "done" for the API.
func TestTurnSave_BeforeDone(t *testing.T) {
	r := newTurnSaveRig(t, callTurn("c1", "search", `{"query":"komodo"}`), contentTurn("Komodo 1.19 è l'ultima versione. "+prose(20)))
	var rowsAtDone int
	var sid string
	seen, err := r.ask(t, context.Background(), "", "Qual è l'ultima versione di Komodo?", func(ev Event) {
		switch ev.Type {
		case EventSession:
			sid = ev.Data.(map[string]string)["session_id"]
		case EventDone:
			rowsAtDone = len(r.rows(t, sid))
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if rowsAtDone != 1 {
		t.Fatalf("rows when done went out = %d, want 1", rowsAtDone)
	}
	m := r.rows(t, seen.sid)[0]
	if m.Outcome != storage.OutcomeDone || !strings.Contains(m.Content, "Komodo 1.19") || m.RequestID != "req-Qua" {
		t.Errorf("row = outcome %q request %q content %.40q", m.Outcome, m.RequestID, m.Content)
	}
	done := lastOf(seen.events, EventDone).Data.(map[string]interface{})
	if done["saved"] != true || done[DoneUnsaved] != nil {
		t.Errorf("done = saved %v, unsaved %v", done["saved"], done[DoneUnsaved])
	}

	// The archive refuses the next turn.
	r2 := newTurnSaveRig(t, callTurn("c1", "search", `{"query":"komodo"}`), contentTurn("Komodo 1.19 è l'ultima versione. "+prose(20)))
	sess, _ := r2.store.CreateSession("q", "deep")
	r2.refuseWrites(t)
	seen, err = r2.ask(t, context.Background(), sess.ID, "Qual è l'ultima versione di Komodo?", nil)
	if err != nil {
		t.Fatal(err)
	}
	warnAt, doneAt := -1, -1
	for i, ev := range seen.events {
		if ev.Type == EventWarning && ev.Data.(map[string]string)["kind"] == string(WarnKindNotSaved) {
			warnAt = i
		}
		if ev.Type == EventDone {
			doneAt = i
		}
	}
	if warnAt < 0 || doneAt < 0 || warnAt > doneAt {
		t.Fatalf("not-saved warning at %d, done at %d", warnAt, doneAt)
	}
	done = seen.events[doneAt].Data.(map[string]interface{})
	if done["saved"] != false {
		t.Errorf("saved = %v, want false", done["saved"])
	}
	unsaved, _ := done[DoneUnsaved].(*storage.TurnMessage)
	if unsaved == nil || !strings.Contains(unsaved.Content, "Komodo 1.19") || unsaved.Outcome != storage.OutcomeDone ||
		unsaved.SessionID != sess.ID || unsaved.RequestID != "req-Qua" || len(unsaved.Meta) == 0 {
		t.Errorf("the row kept for the API = %+v", unsaved)
	}
	if rows := r2.rows(t, sess.ID); len(rows) != 0 {
		t.Errorf("rows = %d, the archive refused them", len(rows))
	}
}

// Test 2: a research that fails with only reasoning leaves a failed row, with why,
// before the error; nothing says "done".
func TestTurnSave_FailedWithReasoning(t *testing.T) {
	r := newTurnSaveRig(t, reasoningTurn("Penso a come cercare."), reasoningTurn("Ancora niente."))
	sess, _ := r.store.CreateSession("q", "deep")
	var rowsAtError = -1
	seen, err := r.ask(t, context.Background(), sess.ID, "Qual è l'ultima versione di Komodo?", func(ev Event) {
		if ev.Type == EventError && rowsAtError < 0 {
			rowsAtError = len(r.rows(t, sess.ID))
		}
	})
	if err == nil {
		t.Fatal("the research ended well without an answer")
	}
	if lastOf(seen.events, EventDone).Type != "" {
		t.Error("a failed research said done")
	}
	if rowsAtError != 1 {
		t.Fatalf("rows when the error went out = %d, want 1", rowsAtError)
	}
	m := r.rows(t, sess.ID)[0]
	var meta AnswerMeta
	_ = json.Unmarshal(m.Meta, &meta)
	if m.Outcome != storage.OutcomeFailed || m.Content != "" || !strings.Contains(m.Thinking, "Penso") || meta.Error == "" || meta.Loop == nil {
		t.Errorf("row = outcome %q content %q thinking %q error %q", m.Outcome, m.Content, m.Thinking, meta.Error)
	}
}

// Test 3: the Stop before any text leaves a stopped row.
func TestTurnSave_StopBeforeText(t *testing.T) {
	r := newTurnSaveRig(t, callTurn("c1", "search", `{"query":"komodo"}`), contentTurn("mai scritta"))
	sess, _ := r.store.CreateSession("q", "deep")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, err := r.ask(t, ctx, sess.ID, "Qual è l'ultima versione di Komodo?", func(ev Event) {
		if ev.Type == EventStep && ev.Data.(map[string]string)["step"] == "searching" {
			cancel()
		}
	})
	if err == nil {
		t.Fatal("a stopped research ended well")
	}
	rows := r.rows(t, sess.ID)
	if len(rows) != 1 || rows[0].Outcome != storage.OutcomeStopped || rows[0].Content != "" {
		t.Fatalf("rows = %+v", rows)
	}
}

// Test 6 (Astra): a good answer, then four researches failed without text, then a
// new question. The model gets the good pair only: no empty answer, none of the
// failed questions; and a number written only in a failed question is not seen.
func TestTurnSave_ModelHistoryLeavesFailuresOut(t *testing.T) {
	r := newTurnSaveRig(t, callTurn("c1", "search", `{"query":"komodo"}`),
		contentTurn("Le versioni 2963 e 4817 sono citate nella conversazione. "+prose(20)))
	sess, _ := r.store.CreateSession("prima", "deep")
	add := func(m storage.TurnMessage) {
		m.SessionID, m.Role = sess.ID, "assistant"
		if err := r.store.AddMessage(m); err != nil {
			t.Fatal(err)
		}
	}
	add(storage.TurnMessage{Query: "Che cosa è la versione 2963?", Content: "Una versione di prova.", Outcome: storage.OutcomeDone})
	for i := 0; i < 4; i++ {
		add(storage.TurnMessage{Query: "Fallita sulla versione 4817", Thinking: "pensieri", Outcome: storage.OutcomeFailed})
	}
	if rows := r.rows(t, sess.ID); len(rows) != 5 {
		t.Fatalf("whoever reads sees %d rows, want 5", len(rows))
	}
	if _, err := r.ask(t, context.Background(), sess.ID, "Qual è l'ultima versione di Komodo?", nil); err != nil {
		t.Fatal(err)
	}
	msgs, _ := r.model.bodies[0]["messages"].([]interface{})
	var roles []string
	for _, x := range msgs {
		m := x.(map[string]interface{})
		role, _ := m["role"].(string)
		content, _ := m["content"].(string)
		roles = append(roles, role)
		if role == "assistant" && strings.TrimSpace(content) == "" {
			t.Error("an empty answer went to the model")
		}
		if strings.Contains(content, "Fallita") {
			t.Errorf("a failed question went to the model: %q", content)
		}
	}
	if strings.Join(roles, ",") != "system,user,assistant,user" {
		t.Errorf("roles = %v, want the good pair and the new question", roles)
	}
	rows := r.rows(t, sess.ID)
	var meta AnswerMeta
	_ = json.Unmarshal(rows[len(rows)-1].Meta, &meta)
	missing := ""
	for _, m := range meta.Loop.NumbersMissing {
		missing += strings.Join(m.Missing, " ") + " "
	}
	if !strings.Contains(missing, "4817") || strings.Contains(missing, "2963") {
		t.Errorf("numbers not found = %q: 4817 is only in a failed question, 2963 in the good one", missing)
	}
}

func lastOf(events []Event, typ EventType) Event {
	for i := len(events) - 1; i >= 0; i-- {
		if events[i].Type == typ {
			return events[i]
		}
	}
	return Event{}
}
