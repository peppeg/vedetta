package reader

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

// readAt is the day the case 31 pages were saved.
var readAt = time.Date(2026, 11, 30, 16, 0, 0, 0, time.UTC)

func day(s string) time.Time {
	if s == "" {
		return time.Time{}
	}
	t, err := time.Parse(time.DateOnly, s)
	if err != nil {
		panic(err)
	}
	return t
}

// The pages of real case 31 (CASI_REALI 31a, 31b), trimmed to their data.
func TestHTMLDates_Case31(t *testing.T) {
	cases := []struct {
		file, pub, mod string
	}{
		// 31a: a March article read as news of late November.
		{"middleeasteye.html", "2026-03-20", "2026-03-20"},
		// 31b: a live blog begun in May and last updated in June; the site prints
		// the day's date on top, which is not the page's.
		{"today_diretta.html", "2026-05-18", "2026-06-26"},
		// The article's dates, not those of its video (a VideoObject comes after).
		{"aljazeera_video.html", "2026-11-18", "2026-11-19"},
		// Month first, as the meta tag says (11/22/2026 9:07:27 PM); its JSON-LD is
		// not valid JSON (single quotes) and gives nothing.
		{"presstv.html", "2026-11-22", ""},
		// No date in its data: none.
		{"un_press.html", "", ""},
	}
	for _, c := range cases {
		raw, err := os.ReadFile("testdata/dates/" + c.file)
		if err != nil {
			t.Fatal(err)
		}
		pub, mod := HTMLDates(raw)
		if !pub.Equal(day(c.pub)) || !mod.Equal(day(c.mod)) {
			t.Errorf("%s: published %v, modified %v; want %s, %s", c.file, pub.Format(time.DateOnly), mod.Format(time.DateOnly), c.pub, c.mod)
		}
	}
}

func TestHTMLDates_Sources(t *testing.T) {
	cases := []struct {
		name, html, pub, mod string
	}{
		{"meta tags", `<meta property="article:published_time" content="2026-11-04T06:08:00+01:00">
			<meta property="article:modified_time" content="2026-11-04T06:14:16+01:00">`, "2026-11-04", "2026-11-04"},
		{"only updated", `<meta property="og:updated_time" content="2026-09-01T14:12:12.000Z">`, "", "2026-09-01"},
		{"microdata", `<p>By <span itemprop="author">A. Writer</span>, <time itemprop="datePublished" datetime="2025-06-01T23:30:00-04:00">1 June</time></p>`,
			"2025-06-01", ""},
		{"JSON-LD before meta tags", `<meta property="article:published_time" content="2026-01-01">
			<script type="application/ld+json">{"@type":"NewsArticle","datePublished":"2026-02-02"}</script>`, "2026-02-02", ""},
		{"WebPage when there is no article", `<script type="application/ld+json">{"@graph":[
			{"@type":"ImageObject","uploadDate":"2020-01-01"},{"@type":"WebPage","datePublished":"2004-03-15","dateModified":"2026-11-29"}]}</script>`,
			"2004-03-15", "2026-11-29"},
		{"a video's date alone is not the page's", `<script type="application/ld+json">{"@type":"VideoObject","uploadDate":"2026-11-18"}</script>`, "", ""},
		{"control characters in JSON-LD", "<script type=\"application/ld+json\">{\"@type\":\"BlogPosting\",\"headline\":\"a\tb\nc\",\"datePublished\":\"2026-10-02\"}</script>",
			"2026-10-02", ""},
		// The traps of the count: none of these is a date the page declares.
		{"time without itemprop", `<time datetime="2026-11-30">30 novembre 2026</time>`, "", ""},
		{"date in the text", `<header>Lunedì 30 novembre 2026</header><p>Pubblicato il 20 marzo 2026</p>`, "", ""},
		{"HTTP date in a meta tag", `<meta name="date" content="Sat, 28 Nov 2026 22:37:48 GMT">`, "", ""},
		{"day or month, it cannot be told", `<meta name="date" content="03/04/2026">`, "", ""},
	}
	for _, c := range cases {
		pub, mod := HTMLDates([]byte("<html><head>" + c.html + "</head><body></body></html>"))
		if !pub.Equal(day(c.pub)) || !mod.Equal(day(c.mod)) {
			t.Errorf("%s: published %v, modified %v; want %q, %q", c.name, pub, mod, c.pub, c.mod)
		}
	}
}

func TestCheckDates(t *testing.T) {
	cases := []struct {
		name, pub, mod, wantPub, wantMod string
	}{
		{"both fine", "2026-03-20", "2026-06-26", "2026-03-20", "2026-06-26"},
		{"the computers' zero", "1970-01-01", "2026-06-26", "", "2026-06-26"},
		{"an old date that is true", "1991-12-01", "", "1991-12-01", ""},
		{"tomorrow, by the time zones", "2026-12-01", "", "2026-12-01", ""},
		{"in the future", "2026-12-05", "2027-01-01", "", ""},
		{"updated before published", "2026-06-26", "2026-03-20", "2026-06-26", ""},
	}
	for _, c := range cases {
		pub, mod := checkDates(day(c.pub), day(c.mod), readAt)
		if !pub.Equal(day(c.wantPub)) || !mod.Equal(day(c.wantMod)) {
			t.Errorf("%s: %v, %v", c.name, pub, mod)
		}
	}
}

func TestParseDeclaredDate(t *testing.T) {
	cases := map[string]string{
		"2026-03-20T17:29:45+0000":        "2026-03-20",
		"2026-11-04T23:30:00-05:00":       "2026-11-04", // the day the page wrote, not UTC's
		"2026-01-07T07:46:30.000Z":        "2026-01-07",
		"20260320":                        "2026-03-20",
		"2026-02-30":                      "",
		"11/22/2026 9:07:27 PM":           "2026-11-22",
		"22/11/2026":                      "2026-11-22",
		"1793985980":                      "2026-11-06", // MSN via Jina, seconds since 1970
		"1793985980000":                   "2026-11-06", // milliseconds
		"1701051234":                      "2023-11-27", // seconds, not 1701-05-12
		"Mon, 30 Nov 2026 14:29:55 GMT":   "",           // an HTTP date, kept out (isHTTPDate)
		"20 marzo 2026":                   "",
		"":                                "",
		"  2026-11-30T10:00:00+01:00\n  ": "2026-11-30",
	}
	for in, want := range cases {
		if got := parseDeclaredDate(in); !got.Equal(day(want)) {
			t.Errorf("%q: got %v, want %q", in, got, want)
		}
	}
	if !isHTTPDate("Sat, 28 Nov 2026 22:37:48 GMT") || isHTTPDate("2026-11-28T22:37:48Z") {
		t.Error("isHTTPDate")
	}
}

// The http reader keeps the page's dates and not the server's Last-Modified, which
// says "today" for Middle East Eye's March article.
func TestDirectHTTPClient_Dates(t *testing.T) {
	raw, err := os.ReadFile("testdata/dates/middleeasteye.html")
	if err != nil {
		t.Fatal(err)
	}
	page := strings.Replace(string(raw), "</body>", "<p>"+strings.Repeat("Saudi Arabia and the UAE, words of the article. ", 10)+"</p></body>", 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Last-Modified", time.Now().UTC().Format(http.TimeFormat))
		_, _ = w.Write([]byte(page))
	}))
	defer srv.Close()
	h := NewDirectHTTPClient()
	h.client.Transport = http.DefaultTransport // the test server is local
	doc, err := h.readChecked(context.Background(), srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	if doc.Metadata[MetaPublished] != "2026-03-20" || doc.Metadata[MetaModified] != "2026-03-20" {
		t.Errorf("metadata %v", doc.Metadata)
	}
	if d := doc.Dates(); !d.Published.Equal(day("2026-03-20")) || d.File || !d.Read {
		t.Errorf("dates %+v", d)
	}
}

func TestJinaReader_Dates(t *testing.T) {
	content := strings.Repeat("Words of the page. ", 20)
	cases := []struct {
		name, data, pub, mod string
	}{
		{"publishedTime", `"publishedTime":"2026-03-20T17:29:45+0000"`, "2026-03-20", ""},
		{"meta tags first", `"publishedTime":"2026-03-20T17:29:45+0000","metadata":{"article:published_time":"2026-03-19T10:00:00Z","article:modified_time":["2026-03-21T10:00:00Z"]}`,
			"2026-03-19", "2026-03-21"},
		// Jina gives the server's Last-Modified when the page declares nothing
		// (docs.openwebui.com, 30/11/2026).
		{"Last-Modified as publishedTime", `"publishedTime":"Sat, 28 Nov 2026 22:37:48 GMT"`, "", ""},
		{"seconds (MSN)", `"publishedTime":"1793985980"`, "2026-11-06", ""},
		{"nothing", `"metadata":{"og:title":"x"}`, "", ""},
	}
	for _, c := range cases {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"code":200,"data":{"title":"Page","content":"` + content + `",` + c.data + `}}`))
		}))
		doc, err := NewJinaReader(srv.URL).Read(context.Background(), "https://93.184.216.34/x")
		srv.Close()
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if d := doc.Dates(); !d.Published.Equal(day(c.pub)) || !d.Modified.Equal(day(c.mod)) || !d.Read {
			t.Errorf("%s: %+v (metadata %v)", c.name, d, doc.Metadata)
		}
	}
}

func TestExaAndFirecrawl_Dates(t *testing.T) {
	exa := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"results":[{"title":"t","url":"https://example.com/a","text":"words","publishedDate":"2026-03-20T00:00:00.000Z"}],
			"statuses":[{"status":"success","source":"cached"}]}`))
	}))
	defer exa.Close()
	doc, err := NewExaReader("k", exa.URL).Read(context.Background(), "https://example.com/a")
	if err != nil || doc.Metadata[MetaPublished] != "2026-03-20" {
		t.Errorf("exa: %v, %v", err, doc)
	}

	fc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"success":true,"data":{"markdown":"# T\n\nwords","metadata":{"title":"T","sourceURL":"https://example.com/b","statusCode":200,
			"publishedTime":"2026-05-18T07:31:29+02:00","article:modified_time":"2026-06-26T19:13:29+02:00"}}}`))
	}))
	defer fc.Close()
	doc, err = NewFirecrawlClient("k", fc.URL).Read(context.Background(), "https://example.com/b")
	if err != nil || doc.Metadata[MetaPublished] != "2026-05-18" || doc.Metadata[MetaModified] != "2026-06-26" {
		t.Errorf("firecrawl: %v, %v", err, doc)
	}
}

func TestDocumentDates(t *testing.T) {
	cases := []struct {
		meta map[string]string
		want Dates
	}{
		{nil, Dates{}},
		{map[string]string{MetaPublished: "2026-03-20", MetaDatesRead: "true"}, Dates{Published: day("2026-03-20"), Read: true}},
		{map[string]string{MetaFileCreated: "2019-05-03", MetaFileModified: "2019-05-04", MetaDatesRead: "true"},
			Dates{Published: day("2019-05-03"), Modified: day("2019-05-04"), File: true, Read: true}},
		{map[string]string{MetaPublished: "not a day", MetaDatesRead: "true"}, Dates{Read: true}},
		// A copy kept before the readers looked for dates: nothing is known.
		{map[string]string{"description": "x"}, Dates{}},
	}
	for _, c := range cases {
		if got := (&Document{Metadata: c.meta}).Dates(); got != c.want {
			t.Errorf("%v: %+v", c.meta, got)
		}
	}
	if !(*Document)(nil).Dates().IsZero() {
		t.Error("nil document")
	}
}
