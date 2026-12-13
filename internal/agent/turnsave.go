package agent

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"vedetta/internal/storage"
)

// Saving a turn (spec 0.4.4, R05). Every request that ends leaves one row with its
// outcome, written before the "done" event: whoever hears "done" finds the answer
// in the archive. A save that fails is said (the warning, "saved": false in the
// "done" event) and logged, never thrown away.

// WarnKindNotSaved: the answer, or the outcome, could not be written to the archive.
const WarnKindNotSaved WarningKind = "not_saved"

// DoneUnsaved is the key of the "done" event that carries the row a failed save
// could not write. The server takes it out before the event goes to a client, and
// keeps it for the API (apiv1.go).
const DoneUnsaved = "unsaved_message"

// turnSave writes the row of one turn, once.
type turnSave struct {
	store  *storage.Storage
	params SearchParams
	// lost: the archive is there but could not create the conversation (Astra's
	// review of 0.4.4, B1). Not an archive left out: nothing can be saved, and
	// whoever reads is told, at once and in "done".
	lost error

	mu     sync.Mutex
	tried  bool
	err    error
	warned bool
}

type turnSaveKey struct{}

// withTurnSave gives ctx the saver of this turn: the paths that answer (the loop,
// Deep Thought) and ExecuteDeepPath, which saves the outcome when they did not.
func withTurnSave(ctx context.Context, s *turnSave) context.Context {
	return context.WithValue(ctx, turnSaveKey{}, s)
}

// turnSaver is the saver in ctx, or a new one (tests call the loop directly).
func (e *Engine) turnSaver(ctx context.Context, params SearchParams) *turnSave {
	if s, ok := ctx.Value(turnSaveKey{}).(*turnSave); ok && s != nil {
		return s
	}
	return &turnSave{store: e.storage, params: params}
}

// enabled: there is an archive, and a session to write to or one it could not create.
func (s *turnSave) enabled() bool {
	return s.store != nil && (s.params.SessionID != "" || s.lost != nil)
}

// done reports whether the row was already written, or tried.
func (s *turnSave) done() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.tried
}

// save writes msg as the row of this turn; a second call returns the first result.
func (s *turnSave) save(msg storage.TurnMessage) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tried {
		return s.err
	}
	s.tried = true
	if !s.enabled() {
		return nil
	}
	if s.params.SessionID == "" {
		s.err = fmt.Errorf("the conversation could not be created: %w", s.lost)
		log.Printf("[deep] request=%s the turn (%s) was not saved: %v", s.params.RequestID, msg.Outcome, s.err)
		return s.err
	}
	msg.SessionID, msg.Role, msg.Query, msg.RequestID = s.params.SessionID, "assistant", strings.TrimSpace(s.params.Query), s.params.RequestID
	if msg.Mode == "" {
		msg.Mode = "deep"
	}
	s.err = s.store.AddMessage(msg)
	if s.err != nil {
		log.Printf("[deep] session=%s request=%s the turn (%s) was not saved: %v", s.params.SessionID, s.params.RequestID, msg.Outcome, s.err)
	}
	return s.err
}

// saveEnd writes the row of a turn that ended without an answer: stopped when the
// research was stopped (the Stop, Vedetta shutting down), failed with why otherwise.
func (s *turnSave) saveEnd(ctx context.Context, thinking, why string, meta *AnswerMeta) error {
	if meta == nil {
		meta = &AnswerMeta{Version: answerMetaVersion}
	}
	outcome := storage.OutcomeFailed
	if stoppedBy(ctx) {
		outcome, why = storage.OutcomeStopped, ""
	}
	meta.Error = why
	return s.save(storage.TurnMessage{Thinking: thinking, Outcome: outcome, Meta: marshalAnswerMeta(meta)})
}

// stoppedBy: ctx was cancelled (the Stop, a deletion, shutdown), not timed out.
func stoppedBy(ctx context.Context) bool {
	return errors.Is(ctx.Err(), context.Canceled)
}

// answerOutcome is the outcome of a turn that has an answer.
func answerOutcome(ctx context.Context, partial bool) string {
	switch {
	case stoppedBy(ctx):
		return storage.OutcomeStopped
	case partial:
		return storage.OutcomePartial
	default:
		return storage.OutcomeDone
	}
}

// warn tells whoever reads that the archive refused the answer, once: key is
// warning_not_saved, or warning_not_created when the conversation never was.
func (s *turnSave) warn(emit func(Event) error, lang, key string) {
	s.mu.Lock()
	already := s.warned
	s.warned = true
	s.mu.Unlock()
	if already {
		return
	}
	_ = emit(Event{Type: EventWarning, Data: map[string]string{
		"kind": string(WarnKindNotSaved), "warning": StepMessage(lang, key),
	}})
}

// markSaved says in the "done" event whether the answer is in the archive. When it
// is not, whoever reads is warned first, and the row goes with the event for the
// API, which keeps it in memory (DoneUnsaved).
func markSaved(done map[string]interface{}, s *turnSave, err error, row storage.TurnMessage, emit func(Event) error, lang string) {
	if !s.enabled() {
		return
	}
	done["saved"] = err == nil
	if err != nil {
		s.warn(emit, lang, "warning_not_saved")
		// The API gives the answer and its data, not the reasoning or the sources:
		// kept for 24 hours, the row weighs as the answer (spec 0.4.4 R07).
		row.Thinking, row.Sources = "", nil
		row.SessionID, row.Role, row.Query, row.RequestID = s.params.SessionID, "assistant", strings.TrimSpace(s.params.Query), s.params.RequestID
		if row.CreatedAt.IsZero() {
			row.CreatedAt = time.Now().UTC()
		}
		done[DoneUnsaved] = &row
	}
}
