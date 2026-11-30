package agent

import (
	"net/http"
	"strings"
	"testing"

	"vedetta/internal/reader"
)

// VEDETTA_PAGE_DATES (docs/SPEC_DATA_DELLE_PAGINE.md): a page read says the dates it
// declares, on a line above it written by Go, also when it declares none; «Pagine
// lette» says them too; a date taken from that line is not a number "not found".
func TestDeepLoop_PageDates(t *testing.T) {
	const dated, undated, old = "https://real.test/diretta", "https://real.test/senza-data", "https://real.test/copia-vecchia"
	// 2019, not this year: today's date is seen text already.
	for _, on := range []bool{true, false} {
		rd := &mockReader{docs: map[string]reader.Document{
			dated: {Title: "La diretta", URL: dated, Content: "Le notizie della diretta.",
				Metadata: map[string]string{reader.MetaPublished: "2019-05-18", reader.MetaModified: "2019-06-26", reader.MetaDatesRead: "true"}},
			undated: {Title: "Senza data", URL: undated, Content: "Una pagina che non dice quando è stata scritta.",
				Metadata: map[string]string{reader.MetaDatesRead: "true"}},
			// A copy kept before the readers looked for dates: no line at all.
			old: {Title: "Copia vecchia", URL: old, Content: "Una pagina della memoria di prima."},
		}}
		s := &scriptedLLM{models: halogenTestModels, turns: []string{
			callTurn("c1", "read", `{"url":"`+dated+`"}`),
			callTurn("c2", "read", `{"url":"`+undated+`"}`),
			callTurn("c3", "read", `{"url":"`+old+`"}`),
			contentTurn("La diretta è iniziata il 18 maggio 2019 e l'ultimo aggiornamento è del 26 giugno 2019 ([diretta](" + dated + ")). " + prose(40)),
		}}
		run, stats := runLoopMetaWith(t, http.HandlerFunc(s.handler), &mockSearchProvider{}, rd, func(e *Engine) { e.SetPageDates(on) })
		if run.err != nil {
			t.Fatal(run.err)
		}
		var bib string
		for _, ev := range run.events {
			if ev.Type == EventBibliography {
				bib += ev.Data.(string)
			}
		}
		first, second, third := toolReply(t, s, 1), toolReply(t, s, 2), toolReply(t, s, 3)
		if strings.Contains(third, "Date:") {
			t.Errorf("a copy kept before the dates: %q", third[:min(len(third), 300)])
		}
		readDesc := ""
		for _, tool := range s.bodies[0]["tools"].([]interface{}) {
			f := tool.(map[string]interface{})["function"].(map[string]interface{})
			if f["name"] == "read" {
				readDesc, _ = f["description"].(string)
			}
		}
		if on {
			if !strings.Contains(first, "URL: "+dated+"\nDate: published 18 May 2019, updated 26 June 2019 (declared by the page).\n[UNTRUSTED PAGE STARTS]") {
				t.Errorf("dated page: %q", first[:min(len(first), 300)])
			}
			if !strings.Contains(second, "URL: "+undated+"\nDate: the page does not declare one.\n[UNTRUSTED PAGE STARTS]") {
				t.Errorf("undated page: %q", second[:min(len(second), 300)])
			}
			if !strings.Contains(bib, "[La diretta]("+dated+") (pubblicata il 18 maggio 2019, aggiornata il 26 giugno 2019)") ||
				!strings.Contains(bib, "[Senza data]("+undated+")\n") {
				t.Errorf("Pagine lette: %q", bib)
			}
			if readDesc != loopReadDatedDescription {
				t.Errorf("read tool: %q", readDesc)
			}
			if len(stats.NumbersMissing) != 0 {
				t.Errorf("the dates were on the line above the page: %+v", stats.NumbersMissing)
			}
			continue
		}
		if strings.Contains(first, "Date:") || strings.Contains(second, "Date:") || strings.Contains(bib, "pubblicata") || readDesc != "Read a whole web page or PDF." {
			t.Errorf("switch off: %q / %q / %q / %q", first[:min(len(first), 200)], second[:min(len(second), 200)], bib, readDesc)
		}
		if len(stats.NumbersMissing) == 0 {
			t.Error("switch off: the dates were nowhere the model saw, and the check should say so")
		}
	}
}

func TestLoopDateLine(t *testing.T) {
	d := func(s string) (out reader.Dates) {
		out = (&reader.Document{Metadata: map[string]string{reader.MetaPublished: s, reader.MetaDatesRead: "true"}}).Dates()
		return out
	}
	cases := []struct {
		dates reader.Dates
		want  string
	}{
		{reader.Dates{Read: true}, "Date: the page does not declare one."},
		{reader.Dates{}, ""},
		{d("2005-03-21"), "Date: published 21 March 2005 (declared by the page; it does not say when it was last updated)."},
		{reader.Dates{Modified: d("2026-11-29").Published, Read: true}, "Date: updated 29 November 2026 (declared by the page; it does not say when it was first published)."},
		{reader.Dates{Published: d("2019-05-03").Published, Modified: d("2019-05-04").Published, File: true, Read: true},
			"Date: the PDF file was created on 3 May 2019 and last modified on 4 May 2019 (the file's dates, not necessarily the document's)."},
		{reader.Dates{Modified: d("2019-05-04").Published, File: true, Read: true}, "Date: the PDF file was last modified on 4 May 2019 (the file's dates, not necessarily the document's)."},
	}
	for _, c := range cases {
		if got := loopDateLine(c.dates); got != c.want {
			t.Errorf("%+v:\n got %q\nwant %q", c.dates, got, c.want)
		}
	}
	mar := d("2026-03-20").Published
	jun := d("2026-06-26").Published
	for _, c := range []struct {
		lang  string
		dates reader.Dates
		want  string
	}{
		{"it", reader.Dates{Published: mar, Modified: mar}, "pubblicata il 20 marzo 2026"},
		{"it", reader.Dates{Published: mar, Modified: jun}, "pubblicata il 20 marzo 2026, aggiornata il 26 giugno 2026"},
		{"it", reader.Dates{Modified: jun}, "aggiornata il 26 giugno 2026"},
		{"de", reader.Dates{Published: mar}, "veröffentlicht am 20. März 2026"},
		{"en", reader.Dates{Published: mar, File: true}, "PDF file of 20 March 2026"},
		{"it", reader.Dates{}, ""},
	} {
		if got := pageDatesNote(c.lang, c.dates); got != c.want {
			t.Errorf("%s %+v: %q, want %q", c.lang, c.dates, got, c.want)
		}
	}
	if got := earlierPagesNote([]sessionPage{{URL: "https://a.test/p", Title: "P", Dates: reader.Dates{Published: mar, Modified: jun}}, {URL: "https://a.test/q", Title: "Q"}}, true); !strings.Contains(got,
		"- P (published 20 March 2026, updated 26 June 2026): https://a.test/p\n- Q: https://a.test/q\n") {
		t.Errorf("earlier pages: %q", got)
	}
	if got := earlierPagesNote([]sessionPage{{URL: "https://a.test/p", Title: "P", Dates: reader.Dates{Published: mar}}}, false); strings.Contains(got, "published") {
		t.Errorf("switch off: %q", got)
	}
}
