package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"vedetta/internal/agent"
	"vedetta/internal/storage"
)

// /api/v1: research for programs (map §4, item 00; docs/SPEC_API_V1.md). A program
// starts a research, goes away, and comes back for the result: the answer, the
// notes, and Vedetta's checks as data. No verdict and no score.
//
// A research is a conversation of the Library: its id is the session's. A follow-up
// (follow_up_of) is a new turn of the same conversation, with the same id.
//
// Within v1 fields are added, never removed or changed in meaning.

const (
	apiQueueMax     = 10              // researches waiting behind the running one (D2)
	apiProbeTimeout = 5 * time.Second // the model's list of models (D5)
	apiJobKeep      = 24 * time.Hour  // how long a finished research's state stays known
)

// apiLanguages are the languages an answer can be asked in.
var apiLanguages = map[string]bool{"it": true, "en": true, "de": true, "fr": true, "es": true}

// apiJob is a research asked through the API, from the queue to its end. What
// it knows lives in memory: after a restart the saved answer is what is left.
type apiJob struct {
	id       string // the session
	turn     int    // which question of the conversation, from 1
	question string
	language string
	created  time.Time
	started  time.Time
	ended    time.Time
	run      *searchRun
	stopped  bool                 // stop was asked
	failure  string               // it could not start
	unsaved  *storage.TurnMessage // the answer the archive refused (spec 0.4.4 R05)
}

// apiQueue runs the API's researches one at a time (D2): the model is one, and two
// researches together slow each other and may run out of room. Searches from the
// page never wait here.
type apiQueue struct {
	mu      sync.Mutex
	waiting []*apiJob
	active  *apiJob
	jobs    map[string]*apiJob // the latest job of each session
}

type apiError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func writeAPIError(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]apiError{"error": {Code: code, Message: msg}})
}

func writeAPIJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

type apiStartRequest struct {
	Question   string `json:"question"`
	Language   string `json:"language,omitempty"`
	FollowUpOf string `json:"follow_up_of,omitempty"`
}

type apiStartResponse struct {
	ID            string `json:"id"`
	Turn          int    `json:"turn"`
	Status        string `json:"status"`
	QueuePosition int    `json:"queue_position,omitempty"`
}

// APIResearch is POST /api/v1/research: start a research.
func (h *Handlers) APIResearch(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeAPIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "a research starts with POST")
		return
	}
	var req apiStartRequest
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields() // a field this version does not know is said, not ignored (D4)
	if err := dec.Decode(&req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_request", "the body is not a valid request: "+err.Error())
		return
	}
	req.Question = strings.TrimSpace(req.Question)
	req.Language = strings.ToLower(strings.TrimSpace(req.Language))
	req.FollowUpOf = strings.TrimSpace(req.FollowUpOf)
	if req.Question == "" {
		writeAPIError(w, http.StatusBadRequest, "question_required", "question is required")
		return
	}
	if req.Language != "" && !apiLanguages[req.Language] {
		writeAPIError(w, http.StatusBadRequest, "language_unsupported", "language must be one of it, en, de, fr, es, or left out")
		return
	}
	store := h.engine.Storage()
	if store == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "storage_off", "this Vedetta keeps no researches, and the API needs them")
		return
	}
	if req.FollowUpOf != "" {
		detail, err := store.GetSession(req.FollowUpOf)
		if err != nil {
			writeAPIError(w, http.StatusInternalServerError, "storage_error", err.Error())
			return
		}
		if detail == nil {
			writeAPIError(w, http.StatusNotFound, "not_found", "no research with the id of follow_up_of")
			return
		}
	}

	// D5: the model must be there, or the caller knows now and not after the retries.
	if err := h.probeModel(r.Context()); err != nil {
		writeAPIError(w, http.StatusServiceUnavailable, "model_unreachable", "the model does not answer: "+err.Error())
		return
	}

	q := &h.api
	q.mu.Lock()
	if q.jobs == nil {
		q.jobs = make(map[string]*apiJob)
	}
	q.pruneLocked()
	if len(q.waiting) >= apiQueueMax {
		q.mu.Unlock()
		w.Header().Set("Retry-After", "60")
		writeAPIError(w, http.StatusTooManyRequests, "queue_full", fmt.Sprintf("%d researches are already waiting: try again later", apiQueueMax))
		return
	}
	id := req.FollowUpOf
	if id != "" && h.busyLocked(id) {
		q.mu.Unlock()
		writeAPIError(w, http.StatusConflict, "busy", "a research is already running or waiting in this conversation")
		return
	}
	if id == "" {
		sess, err := store.CreateSessionFrom(req.Question, "deep", storage.OriginAPI)
		if err != nil {
			q.mu.Unlock()
			writeAPIError(w, http.StatusInternalServerError, "storage_error", err.Error())
			return
		}
		id = sess.ID
	}
	job := &apiJob{id: id, question: req.Question, language: req.Language, created: time.Now(), turn: h.nextTurn(id)}
	q.jobs[id] = job
	q.waiting = append(q.waiting, job)
	q.mu.Unlock()

	h.apiPump()

	q.mu.Lock()
	resp := apiStartResponse{ID: job.id, Turn: job.turn, Status: h.jobStatusLocked(job)}
	if resp.Status == "queued" {
		resp.QueuePosition = q.positionLocked(job)
	}
	q.mu.Unlock()
	w.Header().Set("Location", "/api/v1/research/"+job.id)
	writeAPIJSON(w, http.StatusAccepted, resp)
}

// probeModel asks the model for its list of models, as the Services page does: a
// few seconds, nothing spent.
func (h *Handlers) probeModel(ctx context.Context) error {
	client := h.engine.LLMClient()
	if client == nil {
		return errors.New("no model is set")
	}
	ctx, cancel := context.WithTimeout(ctx, apiProbeTimeout)
	defer cancel()
	_, err := client.ListModels(ctx)
	return err
}

// nextTurn is the number of the next question of a conversation.
func (h *Handlers) nextTurn(id string) int {
	detail, err := h.engine.Storage().GetSession(id)
	if err != nil || detail == nil {
		return 1
	}
	return len(detail.Messages) + 1
}

// busyLocked: a research of the conversation is waiting or running, from the API
// or from the page.
func (h *Handlers) busyLocked(id string) bool {
	if job := h.api.jobs[id]; job != nil {
		if st := h.jobStatusLocked(job); st == "queued" || st == "running" {
			return true
		}
	}
	run := h.runs.get(id)
	return run != nil && !run.isFinished()
}

// apiPump starts the next research when none of the API's is running.
func (h *Handlers) apiPump() {
	q := &h.api
	q.mu.Lock()
	defer q.mu.Unlock()
	if a := q.active; a != nil && a.run != nil && !a.run.isFinished() {
		return
	}
	q.active = nil
	if h.runs.base.Err() != nil {
		return // shutting down: what waits is interrupted
	}
	for len(q.waiting) > 0 {
		job := q.waiting[0]
		q.waiting = q.waiting[1:]
		if h.startJobLocked(job) {
			q.active = job
			return
		}
	}
}

// startJobLocked starts a research of the queue on the registry, as the page does.
func (h *Handlers) startJobLocked(job *apiJob) bool {
	job.turn = h.nextTurn(job.id) // the page may have asked in the conversation meanwhile
	uiLang := job.language
	if uiLang == "" {
		uiLang = "en"
	}
	params := agent.SearchParams{
		SessionID:      job.id,
		Query:          job.question,
		Mode:           "deep",
		UILanguage:     agent.NormalizeLanguage(uiLang),
		AnswerLanguage: job.language,
	}
	h.cfgMu.RLock()
	limit := searchTimeLimit(h.cfg)
	h.cfgMu.RUnlock()
	run := h.runs.start(job.question, job.id, limit, func(ctx context.Context, emit agent.Emitter) error {
		return h.engine.ExecuteDeepPath(ctx, params, emit)
	})
	if run == nil {
		job.failure = "a search was already running in this conversation"
		job.ended = time.Now()
		return false
	}
	job.run, job.started = run, time.Now()
	go func() {
		<-run.done
		h.api.mu.Lock()
		job.ended = time.Now()
		job.unsaved = run.unsavedRow()
		h.api.mu.Unlock()
		h.apiPump()
	}()
	return true
}

// jobStatusLocked is where a job is; a finished one is done, stopped or failed
// only by what was saved, which apiView reads.
func (h *Handlers) jobStatusLocked(job *apiJob) string {
	switch {
	case job.failure != "":
		return "failed"
	case job.run == nil && job.stopped:
		return "stopped"
	case job.run == nil:
		return "queued"
	case !job.run.isFinished():
		return "running"
	default:
		return "finished"
	}
}

func (q *apiQueue) positionLocked(job *apiJob) int {
	for i, j := range q.waiting {
		if j == job {
			return i + 1
		}
	}
	return 0
}

// pruneLocked forgets the researches over for more than apiJobKeep: their answer is
// in the Library.
func (q *apiQueue) pruneLocked() {
	for id, job := range q.jobs {
		if !job.ended.IsZero() && time.Since(job.ended) > apiJobKeep {
			delete(q.jobs, id)
		}
	}
}

// APIResearchItem serves /api/v1/research/{id}, …/stop and …/events.
func (h *Handlers) APIResearchItem(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/v1/research/")
	id, action, _ := strings.Cut(rest, "/")
	id = strings.TrimSpace(id)
	if id == "" {
		writeAPIError(w, http.StatusNotFound, "not_found", "a research id is required")
		return
	}
	if h.engine.Storage() == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "storage_off", "this Vedetta keeps no researches, and the API needs them")
		return
	}
	switch action {
	case "":
		switch r.Method {
		case http.MethodGet:
			h.apiGet(w, r, id)
		case http.MethodDelete:
			h.apiDelete(w, id)
		default:
			w.Header().Set("Allow", "GET, DELETE")
			writeAPIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "GET reads a research, DELETE deletes it")
		}
	case "stop":
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			writeAPIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "a research stops with POST")
			return
		}
		h.apiStop(w, id)
	case "events":
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			writeAPIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "the events are read with GET")
			return
		}
		h.apiEvents(w, r, id)
	default:
		writeAPIError(w, http.StatusNotFound, "not_found", "no such address")
	}
}

// apiResearch is what GET gives.
type apiResearch struct {
	ID            string       `json:"id"`
	Turn          int          `json:"turn"`  // the question described, from 1
	Turns         int          `json:"turns"` // answers saved in the conversation
	Status        string       `json:"status"`
	Question      string       `json:"question"`
	Origin        string       `json:"origin"` // api, or page
	QueuePosition int          `json:"queue_position,omitempty"`
	Progress      *runProgress `json:"progress,omitempty"`
	CreatedAt     *time.Time   `json:"created_at,omitempty"`
	StartedAt     *time.Time   `json:"started_at,omitempty"`
	FinishedAt    *time.Time   `json:"finished_at,omitempty"`
	Result        *apiResult   `json:"result"`
	Error         *apiError    `json:"error"`
}

func (h *Handlers) apiGet(w http.ResponseWriter, r *http.Request, id string) {
	detail, err := h.engine.Storage().GetSession(id)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "storage_error", err.Error())
		return
	}
	if detail == nil {
		writeAPIError(w, http.StatusNotFound, "not_found", "no research with this id")
		return
	}
	turn := 0
	if v := r.URL.Query().Get("turn"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			writeAPIError(w, http.StatusBadRequest, "invalid_turn", "turn is a number from 1")
			return
		}
		turn = n
	}
	view, ok := h.apiView(detail, turn)
	if !ok {
		writeAPIError(w, http.StatusNotFound, "turn_not_found", "this conversation has no such turn")
		return
	}
	writeAPIJSON(w, http.StatusOK, view)
}

// apiView describes a turn of a conversation (0 = the latest): from the job while
// the API knows it, from the saved answers after.
func (h *Handlers) apiView(detail *storage.SessionDetail, turn int) (apiResearch, bool) {
	saved := detail.Messages
	origin := "page"
	if detail.Origin == storage.OriginAPI {
		origin = storage.OriginAPI
	}
	v := apiResearch{ID: detail.ID, Turns: len(saved), Origin: origin}

	q := &h.api
	q.mu.Lock()
	job := q.jobs[detail.ID]
	var jobStatus string
	var position int
	if job != nil {
		jobStatus = h.jobStatusLocked(job)
		position = q.positionLocked(job)
	}
	var jobCopy apiJob
	if job != nil {
		jobCopy = *job
	}
	q.mu.Unlock()

	if turn == 0 {
		turn = len(saved)
		if job != nil && jobCopy.turn > turn {
			turn = jobCopy.turn
		}
		if run := h.runs.get(detail.ID); run != nil && !run.isFinished() && turn == len(saved) {
			turn = len(saved) + 1 // a search of the page
		}
		if turn == 0 {
			turn = 1
		}
	}
	v.Turn = turn
	if turn == 1 {
		v.CreatedAt = localTime(detail.CreatedAt)
	}

	if job != nil && jobCopy.turn == turn {
		v.Question = jobCopy.question
		v.CreatedAt = localTime(jobCopy.created)
		if !jobCopy.started.IsZero() {
			v.StartedAt = localTime(jobCopy.started)
		}
		switch jobStatus {
		case "queued":
			v.Status, v.QueuePosition = "queued", position
			return v, true
		case "running":
			v.Status = "running"
			p, _, _ := jobCopy.run.state()
			v.Progress = &p
			return v, true
		case "stopped":
			v.Status = "stopped"
			return v, true
		case "failed":
			v.Status = "failed"
			v.Error = &apiError{Code: "not_started", Message: jobCopy.failure}
			return v, true
		}
		// Over: the answer, if any, is saved.
		_, failure, _ := jobCopy.run.state()
		if turn <= len(saved) {
			h.fillSaved(&v, saved[turn-1])
			if jobCopy.stopped {
				v.Status = "stopped"
			}
			return v, true
		}
		if unsaved := jobUnsaved(&jobCopy); unsaved != nil {
			// The archive refused the answer: it is given from memory, and said.
			h.fillSaved(&v, *unsaved)
			if jobCopy.stopped {
				v.Status = "stopped"
			}
			v.Error = &apiError{Code: "not_saved", Message: "the answer could not be saved in the archive: it is kept in memory for 24 hours, or until Vedetta restarts"}
			return v, true
		}
		if !jobCopy.ended.IsZero() {
			v.FinishedAt = localTime(jobCopy.ended)
		}
		if jobCopy.stopped {
			v.Status = "stopped"
			return v, true
		}
		v.Status = "failed"
		if failure == "" {
			failure = "the research ended without an answer"
		}
		v.Error = &apiError{Code: "research_failed", Message: failure}
		return v, true
	}

	if turn <= len(saved) {
		h.fillSaved(&v, saved[turn-1])
		return v, true
	}
	if turn == len(saved)+1 {
		if run := h.runs.get(detail.ID); run != nil && !run.isFinished() {
			v.Status = "running"
			v.Question = run.query
			p, _, _ := run.state()
			v.Progress = &p
			return v, true
		}
		// Asked, never answered, and nobody is working on it: Vedetta was restarted,
		// or the page's search failed.
		v.Status = "interrupted"
		if turn == 1 {
			v.Question = detail.Title
		}
		return v, true
	}
	return v, false
}

// fillSaved describes a saved turn, by its outcome (spec 0.4.4 R05): the rows
// saved before 0.4.4 have none, and are answers.
func (h *Handlers) fillSaved(v *apiResearch, msg storage.TurnMessage) {
	v.Question = msg.Query
	v.FinishedAt = localTime(msg.CreatedAt)
	switch msg.Outcome {
	case storage.OutcomeFailed:
		v.Status = "failed"
		why := savedError(msg)
		if why == "" {
			why = "the research ended without an answer"
		}
		v.Error = &apiError{Code: "research_failed", Message: why}
		return
	case storage.OutcomeStopped:
		v.Status = "stopped"
	default:
		v.Status = "done"
	}
	if msg.Content != "" {
		v.Result = apiResultOf(msg)
	}
}

// savedError is why a saved turn ended without an answer.
func savedError(msg storage.TurnMessage) string {
	var meta struct {
		Error string `json:"error"`
	}
	_ = json.Unmarshal(msg.Meta, &meta)
	return meta.Error
}

// jobUnsaved is the answer of a job that the archive refused: from the job once it
// has ended, from its search in the moment before.
func jobUnsaved(job *apiJob) *storage.TurnMessage {
	if job.unsaved != nil {
		return job.unsaved
	}
	if job.run != nil {
		return job.run.unsavedRow()
	}
	return nil
}

// localTime gives every time of the API in the machine's zone, as the pages read
// have it (the database keeps UTC).
func localTime(t time.Time) *time.Time {
	l := t.Local()
	return &l
}

// apiResult is a saved answer, as data.
type apiResult struct {
	Answer          string                 `json:"answer"`             // Markdown, without the notes
	Notes           string                 `json:"notes"`              // Markdown, as the page shows them
	Language        string                 `json:"language,omitempty"` // the language the answer was asked in, and the notes are in
	Provenance      string                 `json:"provenance"`
	Partial         bool                   `json:"partial"`
	Model           string                 `json:"model,omitempty"`
	PagesRead       []agent.PageRead       `json:"pages_read"`
	PagesRemoved    []agent.PageRead       `json:"pages_removed"`
	PagesUnreadable []agent.PageUnreadable `json:"pages_unreadable"`
	Links           []agent.ResearchLink   `json:"links"`
	Checks          apiChecks              `json:"checks"`
	Search          apiSearch              `json:"search"`
	// "not_saved": an answer older than these data (3/12/2026): pages, links and
	// languages are not known.
	Details string `json:"details,omitempty"`
}

type apiChecks struct {
	Quotes          string           `json:"quotes"`    // done, or why there are no quotes
	Sentences       int              `json:"sentences"` // sentences asked for a quote
	SentencesQuoted int              `json:"sentences_quoted"`
	NumbersChecked  int              `json:"numbers_checked"`
	NumbersMissing  []apiNumbersMiss `json:"numbers_missing"`
	NamesMissing    []apiNamesMiss   `json:"names_missing"`
	SentBack        int              `json:"sent_back"` // sentences the review sent back to the model
}

type apiNumbersMiss struct {
	Sentence string   `json:"sentence"`
	Numbers  []string `json:"numbers"`
}

type apiNamesMiss struct {
	Sentence string              `json:"sentence"`
	Names    []string            `json:"names"`
	Near     map[string][]string `json:"near,omitempty"` // spellings close to each name, seen in the sources
}

type apiSearch struct {
	Queries       int      `json:"queries"`
	Empty         int      `json:"empty"`
	EnginesSilent []string `json:"engines_silent"`
	Fallback      bool     `json:"fallback"`               // some searches went to the backup service
	FallbackWhy   string   `json:"fallback_why,omitempty"` // failed, empty (the main one found nothing), both
}

func apiResultOf(msg storage.TurnMessage) *apiResult {
	answer, notes := agent.SplitNotes(msg.Content)
	res := &apiResult{
		Answer: answer, Notes: notes,
		PagesRead: []agent.PageRead{}, PagesRemoved: []agent.PageRead{}, PagesUnreadable: []agent.PageUnreadable{},
		Links:  []agent.ResearchLink{},
		Checks: apiChecks{NumbersMissing: []apiNumbersMiss{}, NamesMissing: []apiNamesMiss{}},
		Search: apiSearch{EnginesSilent: []string{}},
	}
	var meta agent.AnswerMeta
	if len(msg.Meta) == 0 || json.Unmarshal(msg.Meta, &meta) != nil {
		res.Details = "not_saved"
		return res
	}
	res.Provenance, res.Partial = string(meta.Provenance), meta.Partial
	res.Language, res.Model = meta.Language, meta.Model
	res.Search.Queries, res.Search.Empty = meta.SearchQueries, meta.EmptySearches
	for _, f := range meta.UnresponsiveEngines {
		res.Search.EnginesSilent = append(res.Search.EnginesSilent, f.Engine)
	}
	loop := meta.Loop
	if loop == nil {
		res.Details = "not_saved"
		return res
	}
	res.Search.Fallback, res.Search.FallbackWhy = loop.SearchFallback, loop.SearchFallbackWhy
	if loop.Pages != nil {
		res.PagesRead = loop.Pages
	}
	if loop.RemovedPages != nil {
		res.PagesRemoved = loop.RemovedPages
	}
	if loop.UnreadablePages != nil {
		res.PagesUnreadable = loop.UnreadablePages
	}
	if links, ok := agent.ResearchLinks(answer, loop); ok {
		res.Links = links
	} else {
		res.Details = "not_saved"
	}
	if meta.Language == "" {
		res.Details = "not_saved"
	}
	c := &res.Checks
	c.Quotes = loop.Quotes
	if loop.Quotes == "done" {
		c.Sentences = len(loop.QuoteItems)
		for _, it := range loop.QuoteItems {
			if it.State == "found" {
				c.SentencesQuoted++
			}
		}
	}
	c.NumbersChecked = loop.NumbersChecked
	for _, m := range loop.NumbersMissing {
		c.NumbersMissing = append(c.NumbersMissing, apiNumbersMiss{Sentence: m.Sentence, Numbers: m.Missing})
	}
	for _, m := range loop.RewriteNames {
		c.NamesMissing = append(c.NamesMissing, apiNamesMiss{Sentence: m.Sentence, Names: m.Names, Near: m.Spellings})
	}
	c.SentBack = len(loop.ReviewItems)
	return res
}

// apiStop stops a research: one waiting leaves the queue, one running saves what
// it has.
func (h *Handlers) apiStop(w http.ResponseWriter, id string) {
	q := &h.api
	q.mu.Lock()
	if job := q.jobs[id]; job != nil {
		switch h.jobStatusLocked(job) {
		case "queued":
			for i, j := range q.waiting {
				if j == job {
					q.waiting = append(q.waiting[:i], q.waiting[i+1:]...)
					break
				}
			}
			job.stopped, job.ended = true, time.Now()
			q.mu.Unlock()
			writeAPIJSON(w, http.StatusOK, map[string]string{"id": id, "status": "stopped"})
			return
		case "running":
			job.stopped = true
		}
	}
	q.mu.Unlock()
	run := h.runs.get(id)
	if run == nil || run.isFinished() {
		if detail, _ := h.engine.Storage().GetSession(id); detail == nil {
			writeAPIError(w, http.StatusNotFound, "not_found", "no research with this id")
			return
		}
		writeAPIError(w, http.StatusConflict, "not_running", "this research is not running")
		return
	}
	run.cancel()
	writeAPIJSON(w, http.StatusAccepted, map[string]string{"id": id, "status": "stopping"})
}

// apiDelete deletes a research and its conversation, as the Library does.
func (h *Handlers) apiDelete(w http.ResponseWriter, id string) {
	store := h.engine.Storage()
	detail, err := store.GetSession(id)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "storage_error", err.Error())
		return
	}
	if detail == nil {
		writeAPIError(w, http.StatusNotFound, "not_found", "no research with this id")
		return
	}
	q := &h.api
	q.mu.Lock()
	if job := q.jobs[id]; job != nil {
		for i, j := range q.waiting {
			if j == job {
				q.waiting = append(q.waiting[:i], q.waiting[i+1:]...)
				break
			}
		}
		job.stopped = true
		delete(q.jobs, id)
	}
	q.mu.Unlock()
	h.runs.cancelSession(id, 10*time.Second)
	if err := store.DeleteSession(id); err != nil {
		writeAPIError(w, http.StatusInternalServerError, "storage_error", err.Error())
		return
	}
	writeAPIJSON(w, http.StatusOK, map[string]string{"id": id, "status": "deleted"})
}

// apiEvents streams a running research's events, as the page gets them (SSE),
// from ?from=N on.
func (h *Handlers) apiEvents(w http.ResponseWriter, r *http.Request, id string) {
	h.api.mu.Lock()
	queued := false
	if job := h.api.jobs[id]; job != nil {
		queued = h.jobStatusLocked(job) == "queued"
	}
	h.api.mu.Unlock()
	if queued {
		writeAPIError(w, http.StatusConflict, "queued", "this research is waiting in the queue: its events start when it does")
		return
	}
	run := h.runs.get(id)
	if run == nil {
		writeAPIError(w, http.StatusNotFound, "not_running", "no research running with this id; its result is read with GET")
		return
	}
	from, _ := strconv.Atoi(r.URL.Query().Get("from"))
	sse, err := NewSSEWriter(w)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "streaming_unsupported", err.Error())
		return
	}
	run.stream(r.Context(), sse, from)
}
