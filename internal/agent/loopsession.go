package agent

// Follow-ups of the Deep a ciclo (Piano dopo audit 4.4 / D9). A follow-up gets the
// earlier questions and answers without their pages, so a number Vedetta itself
// verified one turn before was flagged as "maybe from memory" (real case 20,
// 09/11/2026). With VEDETTA_DEEP_LOOP_SESSION_PAGES the pages read in the earlier
// turns of the session are seen text for the sentinel's checks again, and the model
// is told which they are and that it may open them again.
//
// Their addresses are in the calls saved with each answer; their text comes from
// the cache, where reading them again costs nothing. A page no longer in the cache
// does not count. Of the copy in the cache counts only what the model had in its
// turn (spec 0.4.4 R01): the beginning saved with the answer, if the copy still
// begins with it; not the rest of a page cut because it did not fit, nor a copy read
// again since.

import (
	"encoding/json"
	"strings"
	"time"

	"vedetta/internal/cache"
	"vedetta/internal/reader"
	"vedetta/internal/storage"
)

// sessionPage is a page read in an earlier turn of the session.
type sessionPage struct {
	URL, Title string
	Text       string       // what counts as seen for the checks: "" when nothing does (spec 0.4.4 R03)
	Dates      reader.Dates // the dates the page declares
	cached     string       // the text in the cache
	fetched    time.Time    // when the copy in the cache was read
	// uncertain: only answers saved before 3/12/2026 with pages taken out, not
	// known which, list it. Told to the model as a page of an earlier turn, not
	// one read (Astra's review of 0.4.4, choice 2).
	uncertain bool
}

// sessionPages returns the pages the earlier answers read that are still in the
// cache, oldest first and each once, how many are gone, and how many count for
// nothing because the copy in the cache is not the one the model had. All of them
// are listed for the model; the text of one counts as seen only when an answer
// that read it can say what the model had (spec 0.4.4 R01, R03). Read in more
// turns, a page counts for the longest text the model had.
func sessionPages(history []storage.TurnMessage, cacheSess *cache.Session) (pages []sessionPage, gone, changed int) {
	at := make(map[string]int) // by normalizeLinkURL: its place in pages, -1 when gone
	differs := make(map[int]bool)
	for _, m := range history {
		var meta AnswerMeta
		if len(m.Meta) == 0 || json.Unmarshal(m.Meta, &meta) != nil || meta.Loop == nil {
			continue
		}
		// Saved before 3/12/2026 with pages taken out: which ones is not known, so
		// none of this answer's pages is evidence, nor read. They stay listed, as
		// pages of earlier turns.
		known := answerKnowsRemoved(meta.Loop)
		removed := removedPages(meta.Loop)
		records := make(map[string]*PageRead, len(meta.Loop.Pages))
		for i := range meta.Loop.Pages {
			records[normalizeLinkURL(meta.Loop.Pages[i].URL)] = &meta.Loop.Pages[i]
		}
		for _, c := range meta.Loop.CallsDetail {
			key := normalizeLinkURL(c.URL)
			if c.Tool != "read" || c.Result != "ok" || key == "" || removed[key] {
				continue
			}
			i, listed := at[key]
			if !listed {
				doc, ok := cacheSess.Page(c.URL)
				if status, _ := classifyRead(doc, nil); !ok || status != readOK {
					gone++
					at[key] = -1
					continue
				}
				title := oneLine(doc.Title)
				if title == "" {
					title = c.URL
				}
				pages = append(pages, sessionPage{URL: c.URL, Title: title, Dates: doc.Dates(), cached: doc.Content, fetched: doc.ExtractedAt, uncertain: true})
				i = len(pages) - 1
				at[key] = i
			}
			if i < 0 || !known {
				continue
			}
			pages[i].uncertain = false
			text, ok := givenText(&pages[i], records[key], meta.Loop, m.CreatedAt)
			if !ok {
				differs[i] = true
			}
			if len(text) > len(pages[i].Text) {
				pages[i].Text = text
			}
		}
	}
	for i := range differs {
		if pages[i].Text == "" {
			changed++
		}
	}
	return pages, gone, changed
}

// givenText is what of the copy in the cache the model had, by one answer that
// read the page: "" when it cannot be said. ok is false when the copy is not the
// one the model had.
func givenText(p *sessionPage, rec *PageRead, loop *LoopStats, answeredAt time.Time) (text string, ok bool) {
	switch {
	case rec != nil && rec.GivenSHA256 != "": // saved since 0.4.4
		if rec.GivenBytes <= len(p.cached) && textSHA256(p.cached[:rec.GivenBytes]) == rec.GivenSHA256 {
			return p.cached[:rec.GivenBytes], true
		}
		return "", false
	case loop.Pages == nil && loop.PagesPartial > 0:
		// Saved before 3/12/2026, with pages cut: which ones is not known.
		return "", true
	case rec != nil && rec.Partial: // the model had a part of it, and which is not known
		return "", true
	case !p.fetched.IsZero() && !answeredAt.IsZero() && p.fetched.After(answeredAt):
		return "", false // read again after the answer: not the copy the model had
	}
	return p.cached, true
}

// pagesReadBefore are the addresses of the pages the earlier answers read, by
// normalizeLinkURL, in the cache or not: a link to one of them leads to a page this
// conversation read. Without it 13 such links were taken out of 11 follow-ups of 80
// (external audit 24/11/2026, BUG-02): the page opened, but did not name its address.
func pagesReadBefore(history []storage.TurnMessage) map[string]string {
	out := make(map[string]string)
	for _, m := range history {
		var meta AnswerMeta
		if len(m.Meta) == 0 || json.Unmarshal(m.Meta, &meta) != nil || meta.Loop == nil {
			continue
		}
		if !answerKnowsRemoved(meta.Loop) {
			continue // which of its pages were taken out is not known: none counts as read
		}
		removed := removedPages(meta.Loop)
		for _, c := range meta.Loop.CallsDetail {
			if key := normalizeLinkURL(c.URL); c.Tool == "read" && c.Result == "ok" && key != "" && out[key] == "" && !removed[key] {
				out[key] = c.URL
			}
		}
	}
	return out
}

// answerKnowsRemoved: the answer says which pages it took out, if any. Not those
// saved before 3/12/2026 with pages taken out, which kept only their number.
func answerKnowsRemoved(loop *LoopStats) bool {
	return loop.PagesRemoved == 0 || len(loop.RemovedPages) > 0
}

// removedPages are the pages an answer took out, by normalizeLinkURL. Saved since
// 3/12/2026; before 0.4.4 their read call still said "ok" (spec 0.4.4 R03).
func removedPages(loop *LoopStats) map[string]bool {
	out := make(map[string]bool, len(loop.RemovedPages))
	for _, p := range loop.RemovedPages {
		out[normalizeLinkURL(p.URL)] = true
	}
	return out
}

// earlierPagesNote goes before the question of a follow-up: titles and addresses
// only. It states what is there, it is not a rule for the writer.
func earlierPagesNote(pages []sessionPage, dates bool) string {
	var b strings.Builder
	list := func(head string, uncertain bool) {
		started := false
		for _, p := range pages {
			if p.uncertain != uncertain {
				continue
			}
			if !started {
				b.WriteString(head + "\n")
				started = true
			}
			date := ""
			if dates {
				date = earlierPageDate(p.Dates)
			}
			b.WriteString("- " + pageTitle(p.Title) + date + ": " + p.URL + "\n")
		}
		if started {
			b.WriteString("\n")
		}
	}
	list("Pages read earlier in this conversation. Their text is not above: open one again with read if you need it.", false)
	// Answers saved before 3/12/2026 that took out pages without saying which.
	list("Pages from earlier turns in this conversation. Open one again with read if you need its contents.", true)
	return b.String()
}
