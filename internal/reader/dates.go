package reader

// The dates a page declares about itself (docs/SPEC_DATA_DELLE_PAGINE.md, map §4
// item A). Real case 31, 30/11/2026: a March article and a June live blog were
// given as news of late November, and the date was in the pages' data all along.
//
// Only what the page declares in its data counts: JSON-LD, meta tags, and the
// elements marked itemprop="datePublished"/"dateModified". Never a date written in
// the text or in the site's header (today.it prints the day's date on top of a
// June live blog), never the server's Last-Modified (Middle East Eye says "today"
// for a March article), never a date in the address.

import (
	"bytes"
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/html"
)

// The Metadata keys of a Document that hold its dates, as YYYY-MM-DD: the day the
// page declares, in the page's own time zone.
const (
	MetaPublished    = "published"     // the page says it was published that day
	MetaModified     = "modified"      // the page says it was last updated that day
	MetaFileCreated  = "file_created"  // a PDF file was created that day
	MetaFileModified = "file_modified" // a PDF file was last modified that day
	// MetaDatesRead says that the reader looked for the dates: without it the
	// document comes from a reader that does not, or from a copy kept before
	// readers did (the page memory, the corpora of the replay rounds), and nothing
	// can be said of its dates.
	MetaDatesRead = "dates_read"
)

// Dates are the dates a document declares about itself; zero = not declared.
type Dates struct {
	Published, Modified time.Time
	// File: the dates of a PDF file, which are not always the document's.
	File bool
	// Read: the reader looked for them (MetaDatesRead). When it did not, a
	// document without dates says nothing about the page.
	Read bool
}

// IsZero tells whether the document declares no date at all.
func (d Dates) IsZero() bool { return d.Published.IsZero() && d.Modified.IsZero() }

// Dates are the dates the document declares, from its Metadata.
func (d *Document) Dates() Dates {
	if d == nil {
		return Dates{}
	}
	read := d.Metadata[MetaDatesRead] == "true"
	pub, mod := metaDay(d.Metadata[MetaPublished]), metaDay(d.Metadata[MetaModified])
	if !pub.IsZero() || !mod.IsZero() {
		return Dates{Published: pub, Modified: mod, Read: true}
	}
	pub, mod = metaDay(d.Metadata[MetaFileCreated]), metaDay(d.Metadata[MetaFileModified])
	if !pub.IsZero() || !mod.IsZero() {
		return Dates{Published: pub, Modified: mod, File: true, Read: true}
	}
	return Dates{Read: read}
}

func metaDay(s string) time.Time {
	t, err := time.Parse(time.DateOnly, s)
	if err != nil {
		return time.Time{}
	}
	return t
}

// setDates writes the dates found into meta, as YYYY-MM-DD, after dropping the
// impossible ones (checkDates), and says that the reader looked for them, found or
// not (MetaDatesRead). pubKey and modKey are MetaPublished and MetaModified, or the
// PDF file's keys.
func setDates(meta map[string]string, pubKey, modKey string, pub, mod time.Time, readAt time.Time) {
	meta[MetaDatesRead] = "true"
	pub, mod = checkDates(pub, mod, readAt)
	if !pub.IsZero() {
		meta[pubKey] = pub.Format(time.DateOnly)
	}
	if !mod.IsZero() {
		meta[modKey] = mod.Format(time.DateOnly)
	}
}

// checkDates drops the dates that cannot be true: in the future (more than a day
// after the reading), the computers' zero (1 January 1970), and an update before
// the publication. A very old date may well be true (an Alf comic of December
// 1991, in the count of 30/11/2026).
func checkDates(pub, mod, readAt time.Time) (time.Time, time.Time) {
	ok := func(t time.Time) bool {
		if t.IsZero() || t.After(readAt.Add(24*time.Hour)) {
			return false
		}
		y, m, d := t.Date()
		return y > 1 && !(y == 1970 && m == time.January && d == 1)
	}
	if !ok(pub) {
		pub = time.Time{}
	}
	if !ok(mod) {
		mod = time.Time{}
	}
	if !pub.IsZero() && !mod.IsZero() && dayOf(mod).Before(dayOf(pub)) {
		mod = time.Time{}
	}
	return pub, mod
}

func dayOf(t time.Time) time.Time {
	y, m, d := t.Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}

var (
	isoDayRe  = regexp.MustCompile(`^(\d{4})-?(\d{2})-?(\d{2})`)
	slashDay  = regexp.MustCompile(`^(\d{1,2})/(\d{1,2})/(\d{4})\b`)
	httpDayRe = regexp.MustCompile(`^(Mon|Tue|Wed|Thu|Fri|Sat|Sun), \d{2} [A-Z][a-z]{2} \d{4} \d{2}:\d{2}:\d{2} GMT$`)
	secondsRe = regexp.MustCompile(`^\d{9,13}$`)
)

// parseDeclaredDate reads a date as pages write it in their data: ISO 8601 above
// all ("2026-03-20T17:29:45+0000", "2026-03-20", "20260320"), the month/day/year of
// some sites ("11/22/2026 9:07:27 PM") when it cannot be read otherwise, and the
// seconds (or milliseconds) since 1970 that MSN sends to Jina. The day is the one
// the page wrote, in its own time zone, as a date with no time zone of its own.
func parseDeclaredDate(s string) time.Time {
	s = strings.TrimSpace(s)
	if secondsRe.MatchString(s) { // before ISO: 1701051234 is not 1701-05-12
		n, _ := strconv.ParseInt(s, 10, 64)
		if len(s) >= 12 {
			n /= 1000
		}
		return dayOf(time.Unix(n, 0).UTC())
	}
	if m := isoDayRe.FindStringSubmatch(s); m != nil {
		y, _ := strconv.Atoi(m[1])
		mo, _ := strconv.Atoi(m[2])
		d, _ := strconv.Atoi(m[3])
		return validDay(y, mo, d)
	}
	if m := slashDay.FindStringSubmatch(s); m != nil {
		a, _ := strconv.Atoi(m[1])
		b, _ := strconv.Atoi(m[2])
		y, _ := strconv.Atoi(m[3])
		switch {
		case a <= 12 && b > 12: // 11/22/2026: month first
			return validDay(y, a, b)
		case b <= 12 && a > 12: // 22/11/2026: day first
			return validDay(y, b, a)
		}
		return time.Time{} // 03/04/2026: March or April, it cannot be told
	}
	return time.Time{}
}

// validDay is the day y-m-d, zero when there is no such day (2026-02-30).
func validDay(y, m, d int) time.Time {
	t := time.Date(y, time.Month(m), d, 0, 0, 0, 0, time.UTC)
	if t.Year() != y || int(t.Month()) != m || t.Day() != d {
		return time.Time{}
	}
	return t
}

// isHTTPDate tells whether s is written as an HTTP header date ("Sat, 28 Nov 2026
// 22:37:48 GMT"). Jina gives the server's Last-Modified so, as publishedTime, when
// the page declares nothing (the count of 30/11/2026: the Open WebUI documentation,
// the forecast of a weather site): it is not a date the page declares.
func isHTTPDate(s string) bool { return httpDayRe.MatchString(strings.TrimSpace(s)) }

// The meta tags that declare when a page was published and when it was updated, in
// order of preference, by their name or property in lower case.
var (
	publishedMeta = []string{
		"article:published_time", "datepublished", "og:published_time", "citation_publication_date", "citation_date",
		"citation_online_date", "dc.date.issued", "dcterms.issued", "dcterms.created", "parsely-pub-date", "sailthru.date",
		"pubdate", "publishdate", "publish-date", "publish_date", "article.published", "dc.date", "date",
		"article_date_original", "originalpublicationdate", "cxenseparse:recs:publishtime",
		"publishedtime", // Firecrawl's name for article:published_time
	}
	modifiedMeta = []string{
		"article:modified_time", "datemodified", "og:updated_time", "dcterms.modified", "article.updated", "lastmod",
		"revised", "last-modified",
		"modifiedtime", // Firecrawl's name for article:modified_time
	}
)

// metaTagDates are the dates of a page's meta tags, given as name → value with the
// names in lower case.
func metaTagDates(meta map[string]string) (pub, mod time.Time) {
	for _, k := range publishedMeta {
		if v := meta[k]; v != "" && !isHTTPDate(v) {
			if t := parseDeclaredDate(v); !t.IsZero() {
				pub = t
				break
			}
		}
	}
	for _, k := range modifiedMeta {
		if v := meta[k]; v != "" && !isHTTPDate(v) {
			if t := parseDeclaredDate(v); !t.IsZero() {
				mod = t
				break
			}
		}
	}
	return pub, mod
}

// HTMLDates are the dates an HTML page declares: the JSON-LD of its article first,
// then its meta tags and the elements marked with itemprop.
func HTMLDates(raw []byte) (pub, mod time.Time) {
	node, err := html.Parse(bytes.NewReader(raw))
	if err != nil {
		return time.Time{}, time.Time{}
	}
	var ld []ldDate
	meta := map[string]string{}
	var walk func(n *html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode {
			switch strings.ToLower(n.Data) {
			case "script":
				if t := strings.ToLower(strings.TrimSpace(attrOf(n, "type"))); strings.HasPrefix(t, "application/ld+json") {
					var b strings.Builder
					for c := n.FirstChild; c != nil; c = c.NextSibling {
						if c.Type == html.TextNode {
							b.WriteString(c.Data)
						}
					}
					ld = append(ld, jsonLDDates(b.String())...)
				}
				return
			case "meta":
				key := strings.ToLower(strings.TrimSpace(firstAttr(n, "property", "name", "itemprop", "http-equiv")))
				if v := strings.TrimSpace(firstAttr(n, "content", "datetime")); key != "" && v != "" {
					if _, seen := meta[key]; !seen {
						meta[key] = v
					}
				}
			default:
				// <time itemprop="datePublished" datetime="…">, <span itemprop="dateModified" content="…">
				switch key := strings.ToLower(strings.TrimSpace(attrOf(n, "itemprop"))); key {
				case "datepublished", "datemodified":
					if v := strings.TrimSpace(firstAttr(n, "datetime", "content")); v != "" {
						if _, seen := meta[key]; !seen {
							meta[key] = v
						}
					}
				}
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(node)
	pub, mod = pickLDDates(ld)
	if pub.IsZero() && mod.IsZero() {
		pub, mod = metaTagDates(meta)
	}
	return pub, mod
}

// firstAttr is the value of the first of keys that n has, "" when none.
func firstAttr(n *html.Node, keys ...string) string {
	for _, k := range keys {
		if v := attrOf(n, k); v != "" {
			return v
		}
	}
	return ""
}

// ldDate is one object of a page's JSON-LD and the dates it declares.
type ldDate struct {
	typ      string
	pub, mod time.Time
}

var (
	// articleLD are the types of an article: what the page is about.
	articleLD = regexp.MustCompile(`(?i)Article|BlogPosting|Posting|Report|ScholarlyArticle|TechArticle|LiveBlog|Review|Recipe|HowTo|QAPage|Question|Event|Dataset|SoftwareSourceCode|Book|Chapter`)
	// notPageLD are the types whose dates are not the page's: a video, a picture, a
	// person, a comment.
	notPageLD = regexp.MustCompile(`(?i)VideoObject|ImageObject|MediaObject|Comment|Person|Organization|BreadcrumbList`)
)

// jsonLDDates are the objects with a date in one JSON-LD block, in the order of
// the block. A block that is not valid JSON is tried once more without control
// characters, which some sites leave in.
func jsonLDDates(raw string) []ldDate {
	var v any
	if json.Unmarshal([]byte(raw), &v) != nil {
		clean := strings.Map(func(r rune) rune {
			if r < 0x20 {
				return ' '
			}
			return r
		}, raw)
		if json.Unmarshal([]byte(clean), &v) != nil {
			return nil
		}
	}
	var out []ldDate
	walkLD(v, &out, 0)
	return out
}

// walkLD collects the dated objects of a JSON-LD value, through @graph and the
// properties that hold the page's main object. It does not go into the updates of
// a live blog, which carry their own dates.
func walkLD(v any, out *[]ldDate, depth int) {
	if depth > 8 {
		return
	}
	switch o := v.(type) {
	case []any:
		for _, x := range o {
			walkLD(x, out, depth+1)
		}
	case map[string]any:
		d := ldDate{typ: ldType(o["@type"])}
		for _, k := range []string{"datePublished", "dateCreated", "uploadDate", "coverageStartTime"} {
			if s, ok := o[k].(string); ok && d.pub.IsZero() {
				d.pub = parseDeclaredDate(s)
			}
		}
		if s, ok := o["dateModified"].(string); ok {
			d.mod = parseDeclaredDate(s)
		}
		if !d.pub.IsZero() || !d.mod.IsZero() {
			*out = append(*out, d)
		}
		for _, k := range []string{"@graph", "mainEntity", "mainEntityOfPage", "itemListElement", "hasPart"} {
			if x, ok := o[k]; ok {
				walkLD(x, out, depth+1)
			}
		}
	}
}

func ldType(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case []any:
		var parts []string
		for _, x := range t {
			if s, ok := x.(string); ok {
				parts = append(parts, s)
			}
		}
		return strings.Join(parts, ",")
	}
	return ""
}

// pickLDDates chooses the object whose dates are the page's: the article if there
// is one, otherwise the WebPage, otherwise any object that is not a video, a
// picture, a person or a comment.
func pickLDDates(ld []ldDate) (pub, mod time.Time) {
	tiers := []func(string) bool{
		func(t string) bool { return articleLD.MatchString(t) },
		func(t string) bool { return strings.Contains(t, "WebPage") },
		func(string) bool { return true },
	}
	for _, tier := range tiers {
		for _, d := range ld {
			if notPageLD.MatchString(d.typ) && !articleLD.MatchString(d.typ) {
				continue
			}
			if tier(d.typ) {
				return d.pub, d.mod
			}
		}
	}
	return time.Time{}, time.Time{}
}

// anyMetaDates are the dates of the meta tags a reader service sends as JSON
// (Jina's metadata, Firecrawl's): a value may be a string or a list of strings,
// and a name may come in any case.
func anyMetaDates(m map[string]any) (pub, mod time.Time) {
	meta := make(map[string]string, len(m))
	for k, v := range m {
		var s string
		switch x := v.(type) {
		case string:
			s = x
		case []any:
			if len(x) > 0 {
				s, _ = x[0].(string)
			}
		}
		if k = strings.ToLower(strings.TrimSpace(k)); s != "" && meta[k] == "" {
			meta[k] = strings.TrimSpace(s)
		}
	}
	return metaTagDates(meta)
}
