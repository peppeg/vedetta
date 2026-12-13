package storage

import (
	"path/filepath"
	"testing"
	"time"
)

// Spec 0.4.4, R05: a turn that ends without an answer leaves a row with its
// outcome, shown to whoever reads; the empty rows saved before 0.4.4 stay out, and
// no old answer changes its number (test 5).
func TestOutcomeRows(t *testing.T) {
	store, err := NewStorage(filepath.Join(t.TempDir(), "v.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	sess, err := store.CreateSession("prima", "deep")
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	add := func(m TurnMessage) {
		t.Helper()
		m.SessionID, m.Role, m.CreatedAt = sess.ID, "assistant", at
		at = at.Add(time.Minute)
		if err := store.AddMessage(m); err != nil {
			t.Fatal(err)
		}
	}
	add(TurnMessage{Query: "uno", Content: "Risposta uno."})
	add(TurnMessage{Query: "vecchia vuota", Thinking: "pensieri"}) // as before 0.4.4: no outcome
	add(TurnMessage{Query: "due", Content: "Risposta due."})
	add(TurnMessage{Query: "fallita", Thinking: "pensieri", Outcome: OutcomeFailed, Meta: []byte(`{"error":"niente"}`)})
	add(TurnMessage{Query: "fermata", Outcome: OutcomeStopped, RequestID: "r-1"})
	add(TurnMessage{Query: "vuota del tutto"}) // nothing at all: not saved, as before

	detail, err := store.GetSession(sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, m := range detail.Messages {
		got = append(got, m.Query+"/"+m.Outcome+"/"+m.RequestID)
	}
	want := []string{"uno//", "due//", "fallita/failed/", "fermata/stopped/r-1"}
	if len(got) != len(want) {
		t.Fatalf("rows = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("rows = %v, want %v", got, want)
		}
	}
	if string(detail.Messages[2].Meta) != `{"error":"niente"}` || detail.Messages[2].Thinking != "pensieri" {
		t.Errorf("failed row = %+v", detail.Messages[2])
	}
	if n := countMessages(t, store, sess.ID); n != 5 {
		t.Errorf("rows in the table = %d, want 5 (the old empty one is kept, not shown)", n)
	}
}
