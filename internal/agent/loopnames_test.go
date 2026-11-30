package agent

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"vedetta/internal/llm"
	"vedetta/internal/reader"
	"vedetta/internal/search"
)

func TestRewriteNames(t *testing.T) {
	seen := "Le corse Virtu da Pozzallo a Malta partono la sera.\nhttps://www.virtuferries.com/orario"
	draft := "Le corse partono la sera, secondo Zorbatek."
	answer := "# Orari Virtu\n\n" +
		"Le corse da Pozzollo verso Malta partono la sera. " + // misspelled, and near a word seen
		"Lo conferma anche l'IRPI del CSSS. " + // seen nowhere
		"Lo scrive Zorbatek. " + // seen nowhere, but in the draft: already checked
		"Il sito di Virtu lo conferma."
	got := rewriteNames(answer, draft, "it", seen)
	want := []NameMiss{
		{Sentence: "Le corse da Pozzollo verso Malta partono la sera.", Names: []string{"Pozzollo"}, Spellings: map[string][]string{"Pozzollo": {"Pozzallo"}}},
		{Sentence: "Lo conferma anche l'IRPI del CSSS.", Names: []string{"IRPI", "CSSS"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %#v\nwant %#v", got, want)
	}
	if got := rewriteNames(draft, draft, "it", seen); got != nil {
		t.Errorf("the draft itself: %#v", got)
	}
}

func TestRewriteNamesNote(t *testing.T) {
	if rewriteNamesNote("it", nil) != "" {
		t.Error("a note without names")
	}
	misses := []NameMiss{
		{Sentence: "Lo conferma anche l'**IRPI** del CSSS.", Names: []string{"IRPI", "CSSS"}},
		{Sentence: "Le corse da Pozzollo e da Catanio partono la sera.", Names: []string{"Pozzollo", "Catanio"},
			Spellings: map[string][]string{"Pozzollo": {"Pozzallo"}, "Catanio": {"Catania", "Pozzallo"}}},
	}
	got := rewriteNamesNote("it", misses)
	for _, want := range []string{
		"\n\n*Nomi comparsi nella revisione che non stanno nelle pagine lette né nelle anteprime (forse tradotti, dalla memoria del modello o inventati): 4.*\n",
		"- «Lo conferma anche l'IRPI del CSSS.» (IRPI, CSSS)\n",
		"- «Le corse da Pozzollo e da Catanio partono la sera.» (Pozzollo, Catanio; nelle pagine: Pozzallo, Catania)\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in\n%s", want, got)
		}
	}
	if en := rewriteNamesNote("en", misses[1:]); !strings.Contains(en, "in the pages: Pozzallo, Catania") || !strings.Contains(en, "made up): 2.") {
		t.Errorf("en: %s", en)
	}
	many := make([]NameMiss, maxNumberMissesShown+2)
	for i := range many {
		many[i] = NameMiss{Sentence: "Frase.", Names: []string{"Xyz"}}
	}
	if got := rewriteNamesNote("it", many); strings.Count(got, "«Frase.»") != maxNumberMissesShown || !strings.Contains(got, "- altre frasi: 2\n") {
		t.Errorf("cap: %s", got)
	}
}

func TestNameExcerpt(t *testing.T) {
	long := "- **Elementi ancora inspiegati**: la formazione dell'immagine, estrema in superficie, senza pigmenti accertati, " +
		"con proprietà tridimensionali, non è stata replicata da nessuna tecnica conosciuta (persino l'IRPI del CSSS di Torino " +
		"osserva che presentarla come manufatto artistico del XIV secolo ignora che quella tecnica resta ignota)."
	got := nameExcerpt(long, "IRPI", 140)
	if !strings.HasPrefix(got, "…") || !strings.Contains(got, "persino l'IRPI del CSSS") || len(got) > 150 {
		t.Errorf("around the name: %q", got)
	}
	if got := nameExcerpt("- Lo conferma l'**IRPI**.", "IRPI", 140); got != "Lo conferma l'IRPI." {
		t.Errorf("short: %q", got)
	}
	if got := nameExcerpt(long, "Elementi", 140); !strings.HasPrefix(got, "Elementi ancora inspiegati: la formazione") || !strings.HasSuffix(got, "…") {
		t.Errorf("name at the start: %q", got)
	}
	longName := strings.Repeat("Nome", 30) // longer than the cut: no panic, the start
	if got := nameExcerpt("Il "+longName+" è qui, e la frase continua ancora un poco.", longName, 140); !strings.HasPrefix(got, "Il Nome") {
		t.Errorf("long name: %q", got)
	}
}

func TestAnswerSentences_EnglishTitles(t *testing.T) {
	got := answerSentences("Il film è Mrs. Doubtfire, del 1993. Lo cita Mr. Smith, di St. Louis. Ms. Lee lo nega. Fine.")
	want := []string{"Il film è Mrs. Doubtfire, del 1993.", "Lo cita Mr. Smith, di St. Louis.", "Ms. Lee lo nega.", "Fine."}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %q", got)
	}
}

// rewriteNamesRun: a draft sent back (a number and a name seen nowhere), then a
// rewrite that keeps the name, adds two seen nowhere and misspells one seen.
func rewriteNamesRun(t *testing.T, on bool) string {
	t.Helper()
	sp := &mockSearchProvider{results: []search.Result{{Title: "Komodo releases", URL: "https://real.test/komodo", Content: "Komodo 1.19 released"}}}
	rd := &mockReader{docs: map[string]reader.Document{"https://real.test/komodo": {Title: "Komodo", URL: "https://real.test/komodo",
		Content: "Komodo 1.19 is the latest release. " + prose(20)}}}
	s := &scriptedLLM{turns: []string{
		callTurn("c1", "search", `{"query":"komodo release"}`),
		callTurn("c2", "read", `{"url":"https://real.test/komodo"}`),
		contentTurn("L'ultima versione è la 1.19, con 987.654 stelle, secondo Zorbatek. " + prose(30)),
		contentTurn("# Komodo\n\nL'ultima versione è la 1.19, secondo Zorbatek. Lo conferma anche l'IRPI del CSSS, come scrive Komodu. " + prose(30)),
	}}
	srv := httptest.NewServer(http.HandlerFunc(s.handler))
	defer srv.Close()
	engine := NewEngine(sp, rd, llm.NewClient(srv.URL, "", "m"), nil)
	engine.SetDeepLoopMaxCalls(40)
	engine.SetDeepLoopReview(true)
	engine.SetRewriteNames(on)
	var answer string
	err := engine.ExecuteDeepPath(context.Background(), SearchParams{Query: "Qual è l'ultima versione di Komodo?", Mode: "deep", AnswerLanguage: "it"},
		func(ev Event) error {
			if ev.Type == EventToken {
				answer += ev.Data.(string)
			}
			return nil
		})
	if err != nil {
		t.Fatal(err)
	}
	return answer
}

func TestDeepLoop_RewriteNames(t *testing.T) {
	answer := rewriteNamesRun(t, true)
	_, notes, _ := strings.Cut(answer, NotesMarker)
	if !strings.Contains(notes, "Nomi comparsi nella revisione") || !strings.Contains(notes, "(IRPI, CSSS, Komodu; nelle pagine: Komodo)") {
		t.Errorf("notes:\n%s", notes)
	}
	if strings.Contains(notes, "Zorbatek)") {
		t.Errorf("a name of the draft is in the note:\n%s", notes)
	}
	if off := rewriteNamesRun(t, false); strings.Contains(off, "Nomi comparsi nella revisione") {
		t.Errorf("switch off, the note is there:\n%s", off)
	}
}
