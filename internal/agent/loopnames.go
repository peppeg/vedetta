package agent

// The names born in the rewrite (docs/SPEC_NOMI_RISCRITTURA.md, VEDETTA_DEEP_LOOP_REWRITE_NAMES).
// The sentinel checks the names of the first draft and sends back those it cannot
// find; the rewrite that follows was checked by nobody. Real case 29, 28/11/2026:
// "persino l'IRPI del CSSS di Torino osserva..." was born there, and neither name is
// anywhere. At the end Go looks at the names of the answer given that were not in the
// first draft, as the numbers check does for numbers, and the ones found in nothing
// the model saw go in the notes. No second send-back, no call to the model.

import (
	"fmt"
	"regexp"
	"strings"
)

// NameMiss is a sentence of the answer with the names born in the rewrite that are
// in nothing the model saw, and the words of what it saw spelled almost like them.
type NameMiss struct {
	Sentence  string              `json:"sentence"`
	Names     []string            `json:"names"`
	Spellings map[string][]string `json:"spellings,omitempty"`
}

// rewriteNames returns the sentences of answer with names that draft does not
// contain and seen does not either, with the comparison of the first draft's check.
// Headings name a topic and do not count, as there.
func rewriteNames(answer, draft, lang, seen string) []NameMiss {
	inDraft := namesInText(draft)
	present := namesPresent(seen)
	var out []NameMiss
	for _, s := range answerSentences(answer) {
		if strings.HasPrefix(s, "#") {
			continue
		}
		var names []string
		for _, n := range missingNames(s, lang, present) {
			if !inDraft(nameKey(n)) {
				names = append(names, n)
			}
		}
		if len(names) > 0 {
			m := NameMiss{Sentence: s, Names: names}
			if sp := nearSpellings(names, seen); len(sp) > 0 {
				m.Spellings = sp
			}
			out = append(out, m)
		}
	}
	return out
}

// rewriteNamesNote is the note of the names born in the rewrite, in the form of the
// numbers' note: how many, then the sentences with their names and, when there are
// any, the words spelled almost like them ("Pozzollo; nelle pagine: Pozzallo"), so
// that whoever reads can tell a translation or a slip from a name made up.
func rewriteNamesNote(lang string, misses []NameMiss) string {
	if len(misses) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n\n*" + StepMessage(lang, "loop_rewrite_names", nameMissCount(misses)) + "*\n")
	for i, m := range misses {
		if i == maxNumberMissesShown {
			b.WriteString("- " + StepMessage(lang, "loop_numbers_more", len(misses)-i) + "\n")
			break
		}
		detail := strings.Join(m.Names, ", ")
		var near []string
		known := map[string]bool{}
		for _, n := range m.Names {
			for _, w := range m.Spellings[n] {
				if !known[w] {
					known[w] = true
					near = append(near, w)
				}
			}
		}
		if len(near) > 0 {
			detail += "; " + StepMessage(lang, "loop_rewrite_names_near", strings.Join(near, ", "))
		}
		fmt.Fprintf(&b, "- «%s» (%s)\n", nameExcerpt(m.Sentence, m.Names[0], 140), detail)
	}
	return b.String()
}

// nameMissCount is how many names the sentences hold.
func nameMissCount(misses []NameMiss) int {
	n := 0
	for _, m := range misses {
		n += len(m.Names)
	}
	return n
}

// listMarkRe is the mark of a list item at the start of a sentence: "- ", "1. ".
var listMarkRe = regexp.MustCompile(`^\s*(?:[-*+]|\d+[.)])\s+`)

// nameExcerpt is a sentence as the note shows it: without the mark of a list, and
// cut to about n bytes. When the name is beyond the cut, the part around it: the
// sentence of case 29 was a long list item, and its first 140 bytes did not reach
// "IRPI".
func nameExcerpt(s, name string, n int) string {
	s = shortSentence(listMarkRe.ReplaceAllString(s, ""), len(s)) // the same marks taken away, nothing cut
	i := strings.Index(s, name)
	if len(s) <= n || i < 0 || i+len(name) <= n*3/4 {
		return shortSentence(s, n)
	}
	j := -1
	if i > n/3 {
		j = strings.LastIndexByte(s[:i-n/3], ' ')
	}
	if j < 0 {
		return shortSentence(s, n)
	}
	return "…" + shortSentence(s[j+1:], n)
}
