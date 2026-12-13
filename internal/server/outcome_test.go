package server

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"vedetta/config"
	"vedetta/internal/agent"
	"vedetta/internal/llm"
	"vedetta/internal/storage"
)

// Spec 0.4.4, R05: the API says what the archive holds, and what it does not.

// scriptModel answers a chat with text when the last message asks "please-answer",
// and with reasoning only otherwise: a research that thinks and writes nothing.
func scriptModel(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
		for _, m := range req.Messages {
			if m.Role == "user" {
				question = m.Content
			}
		}
		delta := map[string]any{"reasoning_content": "Thinking about it."}
		if strings.Contains(question, "please-answer") {
			delta = map[string]any{"content": "The answer is forty-two."}
		}
		chunk, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"delta": delta, "finish_reason": "stop"}}})
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", chunk)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func apiHandlersOn(t *testing.T, llmURL, path string) (*Handlers, *storage.Storage) {
	t.Helper()
	store, err := storage.NewStorage(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	engine := agent.NewEngine(&dummySearchProvider{}, closedReader{}, llm.NewClient(llmURL, "", "test-model"), store)
	h := NewHandlers(&config.Config{Port: "3030"}, engine)
	t.Cleanup(func() { h.runs.cancelAll(5 * time.Second) })
	return h, store
}

// restarted is a new Vedetta on the same archive: nothing of the old one's memory.
func restarted(t *testing.T, h *Handlers) *Handlers {
	t.Helper()
	nh := NewHandlers(&config.Config{Port: "3030"}, h.engine)
	t.Cleanup(func() { nh.runs.cancelAll(5 * time.Second) })
	return nh
}

// Test 1: the archive refuses the answer: done, with the answer from memory and
// error.code not_saved.
func TestAPIv1_AnswerNotSaved(t *testing.T) {
	m := newFakeModel(t, true)
	path := filepath.Join(t.TempDir(), "api.db")
	h, _ := apiHandlersOn(t, m.srv.URL, path)
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TRIGGER refuse BEFORE INSERT ON messages BEGIN SELECT RAISE(ABORT, 'the disk is full'); END;`); err != nil {
		t.Fatal(err)
	}
	db.Close()

	start := apiStart(t, h, `{"question":"What is the answer?"}`)
	v := waitStatus(t, h, start.ID, "done")
	if v.Error == nil || v.Error.Code != "not_saved" {
		t.Fatalf("error = %+v", v.Error)
	}
	if v.Result == nil || !strings.Contains(v.Result.Answer, "The answer is") || v.Turns != 0 || v.Turn != 1 {
		t.Fatalf("view = %+v, result %+v", v, v.Result)
	}
}

// Test 2: a research that fails with reasoning only is failed, from memory and,
// after a restart, from its row; never the answer before it as done.
func TestAPIv1_FailedIsSaved(t *testing.T) {
	srv := scriptModel(t)
	h, _ := apiHandlersOn(t, srv.URL, filepath.Join(t.TempDir(), "api.db"))
	first := apiStart(t, h, `{"question":"Give me the answer, please-answer"}`)
	waitStatus(t, h, first.ID, "done")
	second := apiStart(t, h, fmt.Sprintf(`{"question":"And why?","follow_up_of":%q}`, first.ID))
	if second.Turn != 2 {
		t.Fatalf("second = %+v", second)
	}
	v := waitStatus(t, h, first.ID, "failed")
	if v.Turn != 2 || v.Turns != 2 || v.Error == nil || v.Error.Code != "research_failed" || v.Result != nil {
		t.Fatalf("failed in memory = %+v (error %+v)", v, v.Error)
	}

	nh := restarted(t, h)
	v = apiRead(t, nh, "/api/v1/research/"+first.ID)
	if v.Status != "failed" || v.Turn != 2 || v.Question != "And why?" || v.Error == nil || v.Error.Code != "research_failed" || v.Error.Message == "" {
		t.Fatalf("failed after a restart = %+v (error %+v)", v, v.Error)
	}
	if v := apiRead(t, nh, "/api/v1/research/"+first.ID+"?turn=1"); v.Status != "done" || v.Result == nil {
		t.Fatalf("turn 1 after a restart = %+v", v)
	}
	// The next question gets turn 3: the failed one keeps its place.
	if s := apiStart(t, nh, fmt.Sprintf(`{"question":"Again, please-answer","follow_up_of":%q}`, first.ID)); s.Turn != 3 {
		t.Fatalf("third = %+v", s)
	}
}
