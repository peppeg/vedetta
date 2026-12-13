package server

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
	"weak"
)

// Spec 0.4.4, R07: the final state of an API research without the events of its
// stream. A research of the API is known for 24 hours; its events are needed for 5
// minutes only (the registry's window, runs.go). The measure (Astra): two lengths
// of streaming with the same final answer, in three moments: running, over with the
// window open, over with the window closed and the request still known.

const memoryAnswer = "The answer is forty-two."

// streamModel streams, for the question "Q: N …", N pieces of reasoning, then
// always the same answer.
func streamModel(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/models") {
			_, _ = w.Write([]byte(`{"data":[{"id":"test-model"}]}`))
			return
		}
		var req struct {
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		n := 0
		for _, m := range req.Messages {
			if i := strings.Index(m.Content, "Q: "); i >= 0 {
				n, _ = strconv.Atoi(strings.Fields(m.Content[i+3:])[0])
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		bw := bufio.NewWriterSize(w, 64<<10)
		for i := 0; i < n; i++ {
			// every piece different, or the loop watch would stop the research
			fmt.Fprintf(bw, "data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"pensiero %d sul punto %d. \"}}]}\n\n", i, i*7+3)
		}
		chunk, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"content": memoryAnswer}, "finish_reason": "stop"}}})
		fmt.Fprintf(bw, "data: %s\n\ndata: [DONE]\n\n", chunk)
		_ = bw.Flush()
	}))
	t.Cleanup(srv.Close)
	return srv
}

func heapNow() int64 {
	for i := 0; i < 3; i++ {
		runtime.GC()
	}
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return int64(ms.HeapAlloc)
}

// memoryBatch runs `each` researches of `pieces` pieces of reasoning through the
// API, and returns a weak pointer to each search. It checks moment (a) on the
// first and moment (b) on the last.
func memoryBatch(t *testing.T, h *Handlers, each, pieces int) []weak.Pointer[searchRun] {
	t.Helper()
	var starts []apiStartResponse
	for i := 0; i < each; i++ {
		starts = append(starts, apiStart(t, h, fmt.Sprintf(`{"question":"Q: %d batch %d"}`, pieces, i))) // one runs, the others wait
	}
	ptrs := make([]weak.Pointer[searchRun], each)
	seen := make([]bool, each)
	grew := false
	waitFor(t, "the batch", func() bool {
		over := 0
		for i, s := range starts {
			if !seen[i] {
				run := h.runs.get(s.ID) // running, or over within the window
				if run != nil {
					ptrs[i], seen[i] = weak.Make(run), true
				}
			}
			if run := h.runs.get(s.ID); run != nil && !run.isFinished() {
				// (a) running: the events grow, as they must
				if frames, _, _ := run.since(0); len(frames) > pieces/2 {
					grew = true
				}
			}
			h.api.mu.Lock()
			job := h.api.jobs[s.RequestID]
			done := job != nil && h.jobStatusLocked(job) == "finished"
			h.api.mu.Unlock()
			if done && seen[i] {
				over++
			}
		}
		return over == each
	})
	for i, ok := range seen {
		if !ok {
			t.Fatalf("research %d was never seen in the registry", i)
		}
	}
	// (b) over, the window open: /events still gives the stream.
	last := starts[len(starts)-1]
	rec := httptest.NewRecorder()
	h.APIResearchItem(rec, httptest.NewRequest(http.MethodGet, "/api/v1/research/"+last.ID+"/events", nil))
	if got := strings.Count(rec.Body.String(), "event: reasoning"); got < pieces {
		t.Errorf("(b) events of a research over, within the window: %d pieces of reasoning, want %d", got, pieces)
	}
	if !grew && pieces >= 2000 {
		t.Logf("(a) no research was caught running with its events (they ran too fast to see)")
	}
	for _, s := range starts {
		v := apiRead(t, h, "/api/v1/research/"+s.ID+"?request_id="+s.RequestID)
		if v.Status != "done" || v.Result == nil || !strings.Contains(v.Result.Answer, memoryAnswer) {
			t.Fatalf("research = %+v", v)
		}
	}
	return ptrs
}

func TestAPIv1_FinishedKeepsNoEvents(t *testing.T) {
	if testing.Short() {
		t.Skip("the memory measure runs 20 researches")
	}
	const each, short, long = 10, 2000, 20000
	for _, unsaved := range []bool{false, true} {
		name := "saved"
		if unsaved {
			name = "unsaved"
		}
		t.Run(name, func(t *testing.T) {
			srv := streamModel(t)
			path := filepath.Join(t.TempDir(), "api.db")
			h, _ := apiHandlersOn(t, srv.URL, path)
			if unsaved {
				refuseRowsOf(t, path, "batch") // every answer stays only in memory (R05)
			}
			window := 300 * time.Millisecond
			h.runs.mu.Lock()
			h.runs.retention = window
			h.runs.mu.Unlock()

			base := heapNow()
			shortRuns := memoryBatch(t, h, each, short)
			time.Sleep(2 * window) // (c) the window closes; the requests are still known
			afterShort := heapNow()
			longRuns := memoryBatch(t, h, each, long)
			time.Sleep(2 * window)
			afterLong := heapNow()

			// The main check: once the window is closed, nothing keeps a search alive,
			// neither the request of the API nor the registry's timer.
			alive := 0
			for _, p := range append(shortRuns, longRuns...) {
				if p.Value() != nil {
					alive++
				}
			}
			shortCost, longCost := afterShort-base, afterLong-afterShort
			t.Logf("(c) %s: 10 researches of %d pieces keep %d KiB, 10 of %d keep %d KiB; searches still alive: %d of %d",
				name, short, shortCost>>10, long, longCost>>10, alive, 2*each)
			if alive > 0 {
				t.Errorf("(c) %d searches over, their window closed, are still in memory", alive)
			}
			// The confirmation, with a wide margin: the long ones keep about what the
			// short ones keep, not ten times their events.
			if longCost > 2*max(shortCost, 0)+(2<<20) {
				t.Errorf("(c) the long researches keep %d KiB against %d KiB of the short ones", longCost>>10, shortCost>>10)
			}
			h.api.mu.Lock()
			known := len(h.api.jobs)
			h.api.mu.Unlock()
			if known != 2*each {
				t.Errorf("the API knows %d requests, want %d", known, 2*each)
			}
		})
	}
}

// Tests 1 and 3: a research over is finished, never queued, with the search let go;
// a stopped one and a failed one stay readable from what the request kept.
func TestAPIv1_FinalStateWithoutTheSearch(t *testing.T) {
	m := newEchoModel(t)
	path := filepath.Join(t.TempDir(), "api.db")
	h, _ := apiHandlersOn(t, m.srv.URL, path)
	refuseRowsOf(t, path, "refuse-me") // their outcome stays in memory only

	done := apiStart(t, h, `{"question":"Q: alpha"}`)
	waitRequest(t, h, done.ID, done.RequestID, "done")
	failed := apiStart(t, h, `{"question":"Q: think-only refuse-me"}`)
	waitRequest(t, h, failed.ID, failed.RequestID, "failed")
	stopped := apiStart(t, h, `{"question":"Q: hold refuse-me"}`)
	waitRequest(t, h, stopped.ID, stopped.RequestID, "running")
	if rec := apiDo(h, http.MethodPost, "/api/v1/research/"+stopped.ID+"/stop", ""); rec.Code != http.StatusAccepted {
		t.Fatalf("stop: %d", rec.Code)
	}
	waitFor(t, "the stopped one to end", func() bool {
		h.api.mu.Lock()
		defer h.api.mu.Unlock()
		return h.api.jobs[stopped.RequestID].phase == jobOver
	})

	h.api.mu.Lock()
	for _, s := range []apiStartResponse{done, failed, stopped} {
		job := h.api.jobs[s.RequestID]
		if job.run != nil || job.phase != jobOver || h.jobStatusLocked(job) != "finished" {
			t.Errorf("%s: run %v, phase %d, status %s", s.RequestID, job.run != nil, job.phase, h.jobStatusLocked(job))
		}
	}
	h.api.mu.Unlock()

	if v := readRequest(t, h, failed.ID, failed.RequestID); v.Status != "failed" || v.Error == nil || v.Error.Code != "research_failed" || v.Error.Message == "" {
		t.Errorf("failed, from memory = %+v (error %+v)", v, v.Error)
	}
	if v := readRequest(t, h, stopped.ID, stopped.RequestID); v.Status != "stopped" || v.FinishedAt == nil {
		t.Errorf("stopped, from memory = %+v", v)
	}
	if v := readRequest(t, h, done.ID, done.RequestID); v.Status != "done" || v.StartedAt == nil {
		t.Errorf("done = %+v", v)
	}
}

// Test 4: with no new POST, a request over for more than 24 hours goes at the
// first read.
func TestAPIv1_OldRequestsGoOnRead(t *testing.T) {
	m := newEchoModel(t)
	path := filepath.Join(t.TempDir(), "api.db")
	h, _ := apiHandlersOn(t, m.srv.URL, path)
	refuseRowsOf(t, path, "refuse-me")
	old := apiStart(t, h, `{"question":"Q: alpha refuse-me"}`)
	waitRequest(t, h, old.ID, old.RequestID, "done")
	h.api.mu.Lock()
	h.api.jobs[old.RequestID].ended = time.Now().Add(-apiJobKeep - time.Minute)
	h.api.mu.Unlock()

	rec := apiDo(h, http.MethodGet, "/api/v1/research/"+old.ID+"?request_id="+old.RequestID, "")
	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), `"request_unknown"`) {
		t.Fatalf("a request over for 24 hours: %d %s", rec.Code, rec.Body.String())
	}
	h.api.mu.Lock()
	n := len(h.api.jobs)
	h.api.mu.Unlock()
	if n != 0 {
		t.Errorf("the API still keeps %d requests", n)
	}
}
