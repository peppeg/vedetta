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
// does not count. The text is the page as the cache holds it: a page that was cut
// in its turn because it did not fit counts whole here.

import (
	"encoding/json"
	"strings"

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
}

// sessionPages returns the pages the earlier answers read that are still in the
// cache, oldest first and each once, and how many are gone. All of them are listed
// for the model; the text of one counts as seen only when an answer that read it
// can say what the model had (spec 0.4.4 R03).
func sessionPages(history []storage.TurnMessage, cacheSess *cache.Session) (pages []sessionPage, gone int) {
	at := make(map[string]int) // by normalizeLinkURL: its place in pages, -1 when gone
	for _, m := range history {
		var meta AnswerMeta
		if len(m.Meta) == 0 || json.Unmarshal(m.Meta, &meta) != nil || meta.Loop == nil {
			continue
		}
		// Saved before 3/12/2026 with pages taken out: which ones is not known, so
		// none of this answer's pages is evidence. They stay listed, as before.
		known := meta.Loop.PagesRemoved == 0 || len(meta.Loop.RemovedPages) > 0
		removed := removedPages(meta.Loop)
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
				pages = append(pages, sessionPage{URL: c.URL, Title: title, Dates: doc.Dates(), cached: doc.Content})
				i = len(pages) - 1
				at[key] = i
			}
			if i >= 0 && known {
				pages[i].Text = pages[i].cached
			}
		}
	}
	return pages, gone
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
		removed := removedPages(meta.Loop)
		for _, c := range meta.Loop.CallsDetail {
			if key := normalizeLinkURL(c.URL); c.Tool == "read" && c.Result == "ok" && key != "" && out[key] == "" && !removed[key] {
				out[key] = c.URL
			}
		}
	}
	return out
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
	if len(pages) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("Pages read earlier in this conversation. Their text is not above: open one again with read if you need it.\n")
	for _, p := range pages {
		date := ""
		if dates {
			date = earlierPageDate(p.Dates)
		}
		b.WriteString("- " + pageTitle(p.Title) + date + ": " + p.URL + "\n")
	}
	b.WriteString("\n")
	return b.String()
}
