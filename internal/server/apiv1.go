package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"vedetta/internal/agent"
	"vedetta/internal/storage"
)

// /api/v1: research for programs (map §4, item 00; docs/SPEC_API_V1.md). A program
// starts a research, goes away, and comes back for the result: the answer, the
// notes, and Vedetta's checks as data. No verdict and no score.
//
// A research is a conversation of the Library: its id is the session's. A follow-up
// (follow_up_of) is a new turn of the same conversation, with the same id. Each
// request accepted has its own request_id, which never changes: a program finds
// its request by it, whatever else was asked in the conversation (spec 0.4.4 R06).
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
// At the end it keeps its final state and lets go of the search, whose events
// only the registry keeps, for its window (spec 0.4.4 R07).
type apiJob struct {
	id        string // the session
	requestID string // this request: new, never changes
	seq       uint64 // the order of acceptance
	turn      int    // which question of the conversation, from 1
	question  string
	language  string
	created   time.Time
	started   time.Time
	ended     time.Time
	phase     jobPhase
	run       *searchRun // while it runs; nil before and after
	stopped   bool       // stop was asked
	failure   string     // it could not start
	// The final state, copied from the search at its end.
	progress   runProgress
	runFailure string               // the first error the search gave
	unsaved    *storage.TurnMessage // the answer the archive refused (spec 0.4.4 R05)
}

type jobPhase int

const (
	jobQueued jobPhase = iota
	jobRunning
	jobOver // finished, stopped, or it could not start
)

// apiQueue runs the API's researches one at a time (D2): the model is one, and two
// researches together slow each other and may run out of room. Searches from the
// page never wait here.
type apiQueue struct {
	mu      sync.Mutex
	waiting []*apiJob
	active  *apiJob
	jobs    map[string]*apiJob // by request_id: every request known, until apiJobKeep after its end
	seq     uint64

	afterRead  func() // tests only: between apiGet's read of the archive and its read of the queue
	afterCheck func() // tests only: between the intake's last look at the conversation and the queue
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
	RequestID     string `json:"request_id"`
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

	// From here to the queue no deletion runs; one that ran during the check of
	// the model may have taken the conversation away: looked at again.
	h.deleting.RLock()
	defer h.deleting.RUnlock()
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
	if h.api.afterCheck != nil {
		h.api.afterCheck()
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
	q.seq++
	job := &apiJob{id: id, requestID: uuid.NewString(), seq: q.seq, question: req.Question, language: req.Language, created: time.Now(), turn: h.nextTurn(id)}
	q.jobs[job.requestID] = job
	q.waiting = append(q.waiting, job)
	q.mu.Unlock()

	h.apiPump()

	q.mu.Lock()
	resp := apiStartResponse{ID: job.id, RequestID: job.requestID, Turn: job.turn, Status: h.jobStatusLocked(job)}
	if resp.Status == "queued" {
		resp.QueuePosition = q.positionLocked(job)
	}
	q.mu.Unlock()
	w.Header().Set("Location", "/api/v1/research/"+job.id+"?request_id="+job.requestID)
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
	if h.liveJobLocked(id) != nil {
		return true
	}
	run := h.runs.get(id)
	return run != nil && !run.isFinished()
}

// liveJobLocked is the request of the API waiting or running in a conversation: at
// most one, since a conversation asks one question at a time.
func (h *Handlers) liveJobLocked(sessionID string) *apiJob {
	for _, job := range h.api.jobs {
		if job.id == sessionID {
			if st := h.jobStatusLocked(job); st == "queued" || st == "running" {
				return job
			}
		}
	}
	return nil
}

// latestJobLocked is the last request the API accepted in a conversation.
func (h *Handlers) latestJobLocked(sessionID string) *apiJob {
	var latest *apiJob
	for _, job := range h.api.jobs {
		if job.id == sessionID && (latest == nil || job.seq > latest.seq) {
			latest = job
		}
	}
	return latest
}

// forgetJobs drops what the API keeps of the conversations being deleted (all of
// them with sessionID ""): the requests waiting leave the queue, and the answers
// kept in memory go with the rest (spec 0.4.4, A1). Whoever deletes then stops the
// search that runs.
func (h *Handlers) forgetJobs(sessionID string) {
	q := &h.api
	q.mu.Lock()
	defer q.mu.Unlock()
	match := func(j *apiJob) bool { return sessionID == "" || j.id == sessionID }
	kept := q.waiting[:0]
	for _, j := range q.waiting {
		if !match(j) {
			kept = append(kept, j)
		}
	}
	q.waiting = kept
	for rid, job := range q.jobs {
		if match(job) {
			job.stopped = true
			if job.phase == jobQueued {
				job.phase = jobOver
			}
			delete(q.jobs, rid)
		}
	}
}

// apiPump starts the next research when none of the API's is running.
func (h *Handlers) apiPump() {
	q := &h.api
	q.mu.Lock()
	defer q.mu.Unlock()
	if a := q.active; a != nil && a.phase == jobRunning {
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
	// The turn given at acceptance holds: the page cannot ask in a conversation where
	// a request of the API waits, and every question leaves its row (spec 0.4.4 R06).
	if n := h.nextTurn(job.id); n != job.turn {
		log.Printf("[api] request=%s session=%s: turn %d at acceptance, %d at the start", job.requestID, job.id, job.turn, n)
	}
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
		RequestID:      job.requestID,
	}
	h.cfgMu.RLock()
	limit := searchTimeLimit(h.cfg)
	h.cfgMu.RUnlock()
	run := h.runs.start(job.question, job.id, limit, func(ctx context.Context, emit agent.Emitter) error {
		return h.engine.ExecuteDeepPath(ctx, params, emit)
	})
	if run == nil {
		job.failure = "a search was already running in this conversation"
		job.ended, job.phase = time.Now(), jobOver
		return false
	}
	job.run, job.started, job.phase = run, time.Now(), jobRunning
	go func() {
		<-run.done
		h.api.mu.Lock()
		// The final state, and the search let go: its events stay in the registry
		// for its window, and no longer here for 24 hours.
		job.progress, job.runFailure, _ = run.state()
		job.unsaved = run.unsavedRow()
		job.ended, job.phase, job.run = time.Now(), jobOver, nil
		h.api.pruneLocked()
		h.api.mu.Unlock()
		h.apiPump()
	}()
	return true
}

// jobStatusLocked is where a job is; a finished one is done, stopped or failed
// by what was saved or kept, which viewJob reads.
func (h *Handlers) jobStatusLocked(job *apiJob) string {
	switch {
	case job.failure != "":
		return "failed"
	case job.phase == jobQueued:
		return "queued"
	case job.phase == jobRunning:
		return "running"
	case job.started.IsZero():
		return "stopped" // over without starting: stopped in the queue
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
	for rid, job := range q.jobs {
		if !job.ended.IsZero() && time.Since(job.ended) > apiJobKeep {
			delete(q.jobs, rid)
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
	RequestID     string       `json:"request_id"` // the request; "" for the page's questions and older ones
	Turn          int          `json:"turn"`       // the question described, from 1: a position among the turns saved
	Turns         int          `json:"turns"`      // turns saved in the conversation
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
	requestID := strings.TrimSpace(r.URL.Query().Get("request_id"))
	read := func() *storage.SessionDetail {
		detail, err := h.engine.Storage().GetSession(id)
		if err != nil {
			writeAPIError(w, http.StatusInternalServerError, "storage_error", err.Error())
			return nil
		}
		if detail == nil {
			if requestID != "" {
				writeAPIError(w, http.StatusNotFound, "request_unknown", requestUnknown)
				return nil
			}
			writeAPIError(w, http.StatusNotFound, "not_found", "no research with this id")
		}
		return detail
	}
	detail := read()
	if detail == nil {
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
	if turn > 0 && requestID != "" {
		writeAPIError(w, http.StatusBadRequest, "invalid_request", "give turn or request_id, not both")
		return
	}
	if h.api.afterRead != nil {
		h.api.afterRead()
	}
	view, missing, stale := h.apiView(detail, turn, requestID)
	// The archive is read before the queue: a search that ended in between is over
	// in the queue and has no row in this copy. Its row, if saved, was written
	// before it ended: a copy read now has it (Astra's review of 0.4.4, B2). A
	// third read only if another search of the conversation ended meanwhile too.
	for reads := 1; stale && reads < 3; reads++ {
		if detail = read(); detail == nil {
			return
		}
		view, missing, stale = h.apiView(detail, turn, requestID)
	}
	switch missing {
	case "request_unknown":
		writeAPIError(w, http.StatusNotFound, "request_unknown", requestUnknown)
	case "turn_not_found":
		writeAPIError(w, http.StatusNotFound, "turn_not_found", "this conversation has no such turn")
	default:
		writeAPIJSON(w, http.StatusOK, view)
	}
}

const requestUnknown = "this request is no longer known: Vedetta was restarted, or it ended more than 24 hours ago without a saved answer"

// apiView describes a turn of a conversation (spec 0.4.4 R06): the request
// request_id, or the turn at position turn, or, with neither, the latest that
// Vedetta knows. A request is read from memory while the API knows it, from its
// saved row after. It returns what is missing, if anything, and stale when what
// it says of a search over rests on a row this copy of the archive lacks.
func (h *Handlers) apiView(detail *storage.SessionDetail, turn int, requestID string) (apiResearch, string, bool) {
	saved := detail.Messages
	origin := "page"
	if detail.Origin == storage.OriginAPI {
		origin = storage.OriginAPI
	}
	v := apiResearch{ID: detail.ID, Turns: len(saved), Origin: origin}

	q := &h.api
	q.mu.Lock()
	q.pruneLocked() // reads forget the old requests too, not only a new POST
	var snap *jobSnap
	pick := func(job *apiJob) {
		if job != nil {
			s := jobSnap{job: *job, status: h.jobStatusLocked(job), position: q.positionLocked(job)}
			snap = &s
		}
	}
	latest := h.latestJobLocked(detail.ID)
	switch {
	case requestID != "":
		if job := q.jobs[requestID]; job != nil && job.id == detail.ID {
			pick(job)
		}
	case turn > len(saved):
		if latest != nil && latest.turn == turn {
			pick(latest)
		}
	case turn == 0:
		if live := h.liveJobLocked(detail.ID); live != nil {
			pick(live)
		} else if latest != nil && latest.turn > len(saved) && !h.pageRunning(detail.ID) {
			pick(latest) // over, and not in the archive: what memory has
		}
	}
	q.mu.Unlock()

	if snap != nil {
		view, stale := h.viewJob(v, saved, *snap)
		return view, "", stale
	}
	if requestID != "" {
		for i, m := range saved {
			if m.RequestID == requestID {
				v.Turn = i + 1
				h.fillSaved(&v, m)
				return v, "", false
			}
		}
		return v, "request_unknown", false
	}
	// A saved turn the API still knows is read from its request: the times too.
	savedTurn := func(n int) apiResearch {
		if s := h.knownJob(detail.ID, saved[n-1].RequestID); s != nil {
			view, _ := h.viewJob(v, saved, *s) // its row is in saved
			return view
		}
		v.Turn = n
		h.fillSaved(&v, saved[n-1])
		return v
	}
	if turn == 0 {
		turn = len(saved)
		if h.pageRunning(detail.ID) {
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
	if turn <= len(saved) {
		return savedTurn(turn), "", false
	}
	if turn == len(saved)+1 {
		if run := h.runs.get(detail.ID); run != nil && !run.isFinished() {
			v.Status = "running"
			v.Question = run.query
			p, _, _ := run.state()
			v.Progress = &p
			return v, "", false
		}
		// Asked, never answered, and nobody is working on it: Vedetta was restarted.
		// Or a search of the page saved its row after this copy was read: stale.
		v.Status = "interrupted"
		if turn == 1 {
			v.Question = detail.Title
		}
		return v, "", true
	}
	return v, "turn_not_found", false
}

// jobSnap is a request as it was under the lock.
type jobSnap struct {
	job      apiJob
	status   string
	position int
}

// knownJob is the request requestID of a conversation, if the API still knows it.
func (h *Handlers) knownJob(sessionID, requestID string) *jobSnap {
	if requestID == "" {
		return nil
	}
	q := &h.api
	q.mu.Lock()
	defer q.mu.Unlock()
	job := q.jobs[requestID]
	if job == nil || job.id != sessionID {
		return nil
	}
	return &jobSnap{job: *job, status: h.jobStatusLocked(job), position: q.positionLocked(job)}
}

func (h *Handlers) pageRunning(sessionID string) bool {
	run := h.runs.get(sessionID)
	return run != nil && !run.isFinished()
}

// viewJob describes a request the API knows: waiting, running, or over, from its
// saved row if it has one, from memory if not. stale: it is over and saved has
// no row of it, which a copy of the archive read before it ended would not.
func (h *Handlers) viewJob(v apiResearch, saved []storage.TurnMessage, s jobSnap) (view apiResearch, stale bool) {
	job := s.job
	v.Turn, v.RequestID, v.Question = job.turn, job.requestID, job.question
	v.CreatedAt = localTime(job.created)
	if !job.started.IsZero() {
		v.StartedAt = localTime(job.started)
	}
	switch s.status {
	case "queued":
		v.Status, v.QueuePosition = "queued", s.position
		return v, false
	case "running":
		v.Status = "running"
		p, _, _ := job.run.state()
		v.Progress = &p
		return v, false
	}
	for i, m := range saved {
		if m.RequestID == job.requestID {
			created, started := v.CreatedAt, v.StartedAt
			v.Turn = i + 1
			h.fillSaved(&v, m) // its outcome says how it ended, a Stop or not (R05)
			v.CreatedAt, v.StartedAt = created, started
			return v, false
		}
	}
	if !job.ended.IsZero() {
		v.FinishedAt = localTime(job.ended)
	}
	switch s.status {
	case "failed":
		v.Status = "failed"
		v.Error = &apiError{Code: "not_started", Message: job.failure}
		return v, true
	case "stopped": // stopped in the queue, and its row could not be saved
		v.Status = "stopped"
		return v, true
	}
	if unsaved := job.unsaved; unsaved != nil {
		// The archive refused the answer: it is given from memory, and said.
		h.fillSaved(&v, *unsaved)
		v.CreatedAt = localTime(job.created)
		v.Error = &apiError{Code: "not_saved", Message: "the answer could not be saved in the archive: it is kept in memory for 24 hours, or until Vedetta restarts"}
		return v, true
	}
	if job.stopped {
		v.Status = "stopped"
		return v, true
	}
	failure := job.runFailure
	v.Status = "failed"
	if failure == "" {
		failure = "the research ended without an answer"
	}
	v.Error = &apiError{Code: "research_failed", Message: failure}
	return v, true
}

// fillSaved describes a saved turn, by its outcome (spec 0.4.4 R05): the rows
// saved before 0.4.4 have none, and are answers.
func (h *Handlers) fillSaved(v *apiResearch, msg storage.TurnMessage) {
	v.Question, v.RequestID = msg.Query, msg.RequestID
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
	Quotes          string `json:"quotes"`    // done, partial, or why there are no quotes
	Sentences       int    `json:"sentences"` // sentences asked for a quote
	SentencesQuoted int    `json:"sentences_quoted"`
	// Sentences not asked, or whose request did not finish: nothing is known of them.
	SentencesUnchecked int              `json:"sentences_unchecked"`
	NumbersChecked     int              `json:"numbers_checked"`
	NumbersMissing     []apiNumbersMiss `json:"numbers_missing"`
	NamesMissing       []apiNamesMiss   `json:"names_missing"`
	SentBack           int              `json:"sent_back"` // sentences the review sent back to the model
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
	if loop.Quotes == "done" || loop.Quotes == "partial" {
		c.Sentences = len(loop.QuoteItems)
		for _, it := range loop.QuoteItems {
			switch it.State {
			case "found":
				c.SentencesQuoted++
			case "unasked":
				c.SentencesUnchecked++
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

// apiStop stops a research: one waiting leaves the queue, and its row says it was
// stopped; one running saves what it has.
func (h *Handlers) apiStop(w http.ResponseWriter, id string) {
	q := &h.api
	q.mu.Lock()
	if job := h.liveJobLocked(id); job != nil {
		switch h.jobStatusLocked(job) {
		case "queued":
			for i, j := range q.waiting {
				if j == job {
					q.waiting = append(q.waiting[:i], q.waiting[i+1:]...)
					break
				}
			}
			job.stopped, job.ended, job.phase = true, time.Now(), jobOver
			// The request was accepted: its row says how it ended (spec 0.4.4 R06),
			// written under the lock so no other question takes its turn. If the
			// archive refuses it, the outcome stays in memory.
			if err := h.engine.Storage().AddMessage(storage.TurnMessage{SessionID: id, Role: "assistant", Query: job.question,
				Mode: "deep", Outcome: storage.OutcomeStopped, RequestID: job.requestID}); err != nil {
				log.Printf("[api] request=%s session=%s stopped in the queue, the row was not saved: %v", job.requestID, id, err)
			}
			rid := job.requestID
			q.mu.Unlock()
			writeAPIJSON(w, http.StatusOK, map[string]string{"id": id, "request_id": rid, "status": "stopped"})
			return
		}
	}
	q.mu.Unlock()
	run := h.runs.get(id)
	if run == nil || run.isFinished() {
		// Over, or about to be in the queue: the Stop changes nothing of how it
		// ended (Astra's review of 0.4.4).
		if detail, _ := h.engine.Storage().GetSession(id); detail == nil {
			writeAPIError(w, http.StatusNotFound, "not_found", "no research with this id")
			return
		}
		writeAPIError(w, http.StatusConflict, "not_running", "this research is not running")
		return
	}
	q.mu.Lock()
	if job := h.liveJobLocked(id); job != nil && job.run == run {
		job.stopped = true // said only if its row cannot be: the row says how it ended
	}
	q.mu.Unlock()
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
	h.deleting.Lock()
	defer h.deleting.Unlock()
	h.forgetJobs(id)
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
	if job := h.liveJobLocked(id); job != nil {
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
