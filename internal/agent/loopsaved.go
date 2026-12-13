package agent

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"time"
)

// What a research saves as data besides its text, for the programs that read it
// through /api/v1 (map §4, item 00, decision D6). Until 3/12/2026 «Pages read» was
// only text in the notes.

// PageRead is a page of «Pages read».
type PageRead struct {
	N     int    `json:"n,omitempty"` // its number in «Pages read»; 0 for a page taken out
	URL   string `json:"url"`
	Title string `json:"title"`
	// The dates the page declares (loopdates.go), as a calendar day: 2006-01-02.
	Published string `json:"published,omitempty"`
	Modified  string `json:"modified,omitempty"`
	FileDate  bool   `json:"file_date,omitempty"` // the dates are a PDF file's, not always the document's
	Partial   bool   `json:"partial,omitempty"`   // the model got only a part of it
	// Why, in order: download (the reader stopped at its limit) or extraction (a PDF
	// not read whole), then room (it did not fit in the conversation). Absent when
	// the page is whole (spec 0.4.4 R02).
	PartialWhy []string `json:"partial_why,omitempty"`
	// When its text was fetched (RFC 3339). FromMemory: from Vedetta's memory, read
	// more than loopMemoryAge before the research, and the model was told so.
	ReadAt     string `json:"read_at,omitempty"`
	FromMemory bool   `json:"from_memory,omitempty"`
	// What of the page's extracted text went to the model: its first GivenBytes
	// bytes, and their SHA-256 in hex. The fingerprint is of that extracted text,
	// before it is wrapped and marked for the model (isolation.go), not of the
	// message sent. A follow-up counts as seen only that text, and only if the
	// copy in the cache still begins with it (spec 0.4.4 R01).
	GivenBytes  int    `json:"given_bytes,omitempty"`
	GivenSHA256 string `json:"given_sha256,omitempty"`
}

// PageUnreadable is a page the model asked to read that did not open.
type PageUnreadable struct {
	URL    string `json:"url"`
	Reason string `json:"reason"`
}

// pagesRead is «Pages read» as data, in its order, and the pages taken out.
func (l *deepLoop) pagesRead() (read, removed []PageRead) {
	for i, k := range l.pageOrder {
		p := pageReadOf(l.pages[k])
		p.N = i + 1
		read = append(read, p)
	}
	for _, p := range l.removed {
		removed = append(removed, pageReadOf(p))
	}
	return read, removed
}

func pageReadOf(p *loopPage) PageRead {
	out := PageRead{URL: p.URL, Title: p.Title, Partial: p.Partial, FileDate: p.Dates.File, FromMemory: !p.ReadOn.IsZero(),
		GivenBytes: len(p.Text), GivenSHA256: textSHA256(p.Text), PartialWhy: p.PartialWhy}
	if !p.Dates.Published.IsZero() {
		out.Published = p.Dates.Published.Format(time.DateOnly)
	}
	if !p.Dates.Modified.IsZero() {
		out.Modified = p.Dates.Modified.Format(time.DateOnly)
	}
	if !p.Fetched.IsZero() {
		out.ReadAt = p.Fetched.Local().Format(time.RFC3339)
	}
	return out
}

// The reasons a page is partial (PageRead.PartialWhy).
const (
	PartialDownload   = "download"
	PartialExtraction = "extraction"
	PartialRoom       = "room"
)

func textSHA256(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

// shortReason keeps the reason a page did not open to one short line: an error
// may carry a whole body.
func shortReason(s string) string {
	s = oneLine(s)
	if r := []rune(s); len(r) > 200 {
		s = string(r[:200]) + "…"
	}
	return s
}

// SplitNotes separates a saved answer into what the model wrote and the notes Go
// appended after it (method, limits, provenance, «Pages read»).
func SplitNotes(content string) (answer, notes string) {
	i := strings.Index(content, NotesMarker)
	if i < 0 {
		return strings.TrimSpace(content), ""
	}
	return strings.TrimSpace(content[:i]), strings.TrimSpace(content[i+len(NotesMarker):])
}

// ResearchLink is a link of an answer and what it is (LinkRead, or a state of
// LoopStats.LinkStates).
type ResearchLink struct {
	URL   string `json:"url"`
	State string `json:"state"`
}

// LinkRead: the model read the page in this research.
const LinkRead = "read"

// ResearchLinks lists the links of answer, each once, in their order: read when the
// model read the page in this research, else the state the link check gave it, else
// unread. A page read and then taken out is not read: the model wrote without it,
// and its link has the state the page shows (spec 0.4.4 R03). ok is false for an
// answer saved before the pages were saved as data: then nothing can be said.
func ResearchLinks(answer string, loop *LoopStats) (links []ResearchLink, ok bool) {
	if loop == nil || (loop.Pages == nil && loop.RemovedPages == nil && loop.PagesRead > 0) {
		return nil, false
	}
	read := map[string]bool{}
	for _, p := range loop.Pages {
		read[normalizeLinkURL(p.URL)] = true
	}
	seen := map[string]bool{}
	links = []ResearchLink{}
	for _, m := range answerLinkRe.FindAllStringSubmatch(answer, -1) {
		u := m[1]
		if u == "" {
			u = m[2]
		}
		k := normalizeLinkURL(u)
		if seen[k] {
			continue
		}
		seen[k] = true
		state := linkUnread
		switch {
		case read[k]:
			state = LinkRead
		case loop.LinkStates[u] != "":
			state = loop.LinkStates[u]
		}
		links = append(links, ResearchLink{URL: u, State: state})
	}
	return links, true
}
