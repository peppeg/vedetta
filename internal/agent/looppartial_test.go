package agent

import (
	"net/http"
	"strings"
	"testing"

	"vedetta/internal/reader"
)

// Spec 0.4.4, R02: one way to say what the model had of a page, and why a page is
// partial: download or extraction, then room.

const bigURL = "https://real.test/grande"

func cutDoc(size int, meta map[string]string) *mockReader {
	return &mockReader{docs: map[string]reader.Document{
		bigURL: {Title: "Grande", URL: bigURL, Content: varied(size, "pezzo"), Metadata: meta},
	}}
}

// readBig reads the page in a conversation of the given model, and returns the
// answer, the saved data and what the model got of the page.
func readBig(t *testing.T, models string, rd *mockReader) (string, LoopStats, string) {
	t.Helper()
	s := &scriptedLLM{models: models, turns: []string{
		callTurn("c1", "read", `{"url":"`+bigURL+`"}`),
		contentTurn("Dalla [pagina](" + bigURL + "). " + prose(20)),
	}}
	run, stats := runLoopMetaWith(t, http.HandlerFunc(s.handler), &mockSearchProvider{}, rd)
	if run.err != nil {
		t.Fatal(run.err)
	}
	tools := toolContents(s.bodies[len(s.bodies)-1])
	if len(tools) != 1 || len(stats.Pages) != 1 {
		t.Fatalf("tool results %d, pages %+v", len(tools), stats.Pages)
	}
	return run.answer, stats, tools[0]
}

const downloadHead = "Only the first part of this page could be downloaded: it is larger than 4 MB."

func TestDeepLoop_PartialWhy(t *testing.T) {
	small := `{"data":[{"id":"m","context_length":32768}]}`
	size := map[string]string{reader.MetaTruncated: "true", reader.MetaTruncatedWhy: "size"}

	// (1) cut at download: the model knows, the notes say so, [download].
	answer, stats, got := readBig(t, halogenTestModels, cutDoc(20000, size))
	if !strings.HasPrefix(got, downloadHead) {
		t.Errorf("the model is not told the page was cut at download: %.200q", got)
	}
	if p := stats.Pages[0]; !p.Partial || strings.Join(p.PartialWhy, ",") != "download" || stats.PagesCutDownload != 1 {
		t.Errorf("page %+v, cut at download %d", p, stats.PagesCutDownload)
	}
	if !strings.Contains(answer, "Pagine più grandi di 4 MB, scaricate solo in parte: 1.") {
		t.Errorf("the notes do not say it: %q", answer)
	}

	// (3) a PDF read in part: as before, [extraction].
	pdf := map[string]string{reader.MetaTruncated: "true", "pages_read": "2", "pages": "5"}
	answer, stats, got = readBig(t, halogenTestModels, cutDoc(20000, pdf))
	if !strings.HasPrefix(got, "Only the first 2 of the 5 pages of this PDF could be read.") {
		t.Errorf("the PDF message changed: %.200q", got)
	}
	if p := stats.Pages[0]; !p.Partial || strings.Join(p.PartialWhy, ",") != "extraction" || stats.PDFsPartial != 1 || stats.PagesCutDownload != 0 {
		t.Errorf("page %+v", p)
	}
	if strings.Contains(answer, "scaricate solo in parte") {
		t.Errorf("a PDF is not a page cut at download: %q", answer)
	}

	// (4) cut at download, then for room: [download, room], and the model is told both.
	_, stats, got = readBig(t, small, cutDoc(150000, size))
	if p := stats.Pages[0]; strings.Join(p.PartialWhy, ",") != "download,room" || stats.PagesPartial != 1 {
		t.Errorf("page %+v", p)
	}
	if !strings.HasPrefix(got, downloadHead) || !strings.Contains(got, "This page is too long for this conversation") {
		t.Errorf("the model is not told both: %.300q", got)
	}

	// Only room, and whole.
	_, stats, _ = readBig(t, small, cutDoc(150000, nil))
	if p := stats.Pages[0]; strings.Join(p.PartialWhy, ",") != "room" {
		t.Errorf("page %+v", p)
	}
	_, stats, got = readBig(t, halogenTestModels, cutDoc(20000, nil))
	if p := stats.Pages[0]; p.Partial || p.PartialWhy != nil || strings.Contains(got, "Only the first") {
		t.Errorf("a whole page: %+v", p)
	}
}
