package reader

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Spec 0.4.4, R02: a page larger than the HTTP reader downloads is cut and marked.

// pageOf is an HTML page of exactly size bytes, with the word last at its end.
func pageOf(size int, last string) string {
	head := "<html><head><title>Grande</title></head><body><p>"
	tail := " " + last + "</p></body></html>"
	fill := strings.Repeat("parola di riempimento ", size/22+1)
	return head + fill[:size-len(head)-len(tail)] + tail
}

func readLocal(t *testing.T, page string) *Document {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(page))
	}))
	defer srv.Close()
	h := NewDirectHTTPClient()
	h.client = srv.Client() // the test server is local
	doc, err := h.readChecked(context.Background(), srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	return doc
}

func TestDirectHTTP_CutAtDownloadIsMarked(t *testing.T) {
	// (1) 5 MiB, a word at the end: cut, and marked.
	doc := readLocal(t, pageOf(5<<20, "zanzibarfine"))
	if doc.Metadata[MetaTruncated] != "true" || doc.Metadata[MetaTruncatedWhy] != "size" {
		t.Errorf("a page of 5 MiB: metadata %v", doc.Metadata)
	}
	if strings.Contains(doc.Content, "zanzibarfine") {
		t.Error("the end of a page of 5 MiB was read")
	}
	// (2) exactly 4 MiB: whole, not marked.
	doc = readLocal(t, pageOf(HTTPMaxBody, "zanzibarfine"))
	if doc.Metadata[MetaTruncated] != "" || doc.Metadata[MetaTruncatedWhy] != "" {
		t.Errorf("a page of exactly 4 MiB is marked: %v", doc.Metadata)
	}
	if !strings.Contains(doc.Content, "zanzibarfine") {
		t.Error("the end of a page of exactly 4 MiB was lost")
	}
}
