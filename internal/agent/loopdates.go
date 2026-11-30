package agent

// The dates a page declares, in the Deep a ciclo (docs/SPEC_DATA_DELLE_PAGINE.md,
// VEDETTA_PAGE_DATES). Real case 31, 30/11/2026: a March article and a June live
// blog were given as news of late November. The model knows today's date; with the
// page's date it can tell a before from an after. No new rule for the writer: the
// line says what the page declares, and that is all.

import (
	"strings"
	"time"

	"vedetta/internal/reader"
)

// loopReadDatedDescription is the read tool's description with the dates on.
const loopReadDatedDescription = "Read a whole web page or PDF, with the date the page declares, when it declares one."

// loopDay writes a declared day for the model: 20 March 2026. The day is the one
// the page wrote, so it is not moved to the local time zone.
func loopDay(t time.Time) string { return t.Format("2 January 2006") }

// loopDateLine is the line above a page read that says its dates, written by Go
// from what the reader found: also when there is none, so that the model knows it
// is missing and does not take it for granted. "" when the reader did not look
// (a copy kept before, a reader without dates): then nothing is said.
func loopDateLine(d reader.Dates) string {
	if !d.Read {
		return ""
	}
	pub, mod := !d.Published.IsZero(), !d.Modified.IsZero()
	if d.File {
		const which = " (the file's dates, not necessarily the document's)."
		switch {
		case pub && mod:
			return "Date: the PDF file was created on " + loopDay(d.Published) + " and last modified on " + loopDay(d.Modified) + which
		case pub:
			return "Date: the PDF file was created on " + loopDay(d.Published) + which
		case mod:
			return "Date: the PDF file was last modified on " + loopDay(d.Modified) + which
		}
	}
	switch {
	case pub && mod:
		return "Date: published " + loopDay(d.Published) + ", updated " + loopDay(d.Modified) + " (declared by the page)."
	case pub:
		return "Date: published " + loopDay(d.Published) + " (declared by the page; it does not say when it was last updated)."
	case mod:
		return "Date: updated " + loopDay(d.Modified) + " (declared by the page; it does not say when it was first published)."
	}
	return "Date: the page does not declare one."
}

// pageDateTexts are the ways the answer may write a page's dates, for the checks
// of numbers: a date the model took from the line above the page was seen.
func pageDateTexts(d reader.Dates) []string {
	var out []string
	for _, t := range []time.Time{d.Published, d.Modified} {
		if !t.IsZero() {
			out = append(out, todayTexts(t)...)
		}
	}
	return out
}

// pageDatesNote is the dates of a page in «Pagine lette», in the answer's language:
// "pubblicata il 20 marzo 2026, aggiornata il 26 giugno 2026", the update only
// when it is another day; "" when the page declares none.
func pageDatesNote(lang string, d reader.Dates) string {
	if d.IsZero() {
		return ""
	}
	if d.File {
		t := d.Published
		if t.IsZero() {
			t = d.Modified
		}
		return StepMessage(lang, "loop_page_file_date", calendarDate(lang, t))
	}
	var parts []string
	if !d.Published.IsZero() {
		parts = append(parts, StepMessage(lang, "loop_page_published", calendarDate(lang, d.Published)))
	}
	if !d.Modified.IsZero() && (d.Published.IsZero() || !sameCalendarDay(d.Published, d.Modified)) {
		parts = append(parts, StepMessage(lang, "loop_page_updated", calendarDate(lang, d.Modified)))
	}
	return strings.Join(parts, ", ")
}

func sameCalendarDay(a, b time.Time) bool {
	ay, am, ad := a.Date()
	by, bm, bd := b.Date()
	return ay == by && am == bm && ad == bd
}

// earlierPageDate is the short date of a page of an earlier turn, for the list the
// follow-up shows the model: " (published 20 March 2026)", "" when none.
func earlierPageDate(d reader.Dates) string {
	switch {
	case d.IsZero():
		return ""
	case d.File && !d.Published.IsZero():
		return " (PDF file created on " + loopDay(d.Published) + ")"
	case d.File:
		return " (PDF file modified on " + loopDay(d.Modified) + ")"
	case !d.Published.IsZero() && !d.Modified.IsZero() && !sameCalendarDay(d.Published, d.Modified):
		return " (published " + loopDay(d.Published) + ", updated " + loopDay(d.Modified) + ")"
	case !d.Published.IsZero():
		return " (published " + loopDay(d.Published) + ")"
	}
	return " (updated " + loopDay(d.Modified) + ")"
}
