package search

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// openAlexAnswer is a trimmed answer of OpenAlex (30/11/2026): one paper with
// everything, one retracted without DOI or abstract, one with nothing to open.
const openAlexAnswer = `{"meta":{"count":3},"results":[
{"id":"https://openalex.org/W1","doi":"https://doi.org/10.1038/s41598-026-60684-7",
 "display_name":"DNA signatures preserved in the official 1978 sample collection of the <i>Shroud of Turin</i>",
 "publication_year":2026,"publication_date":"2026-07-09","type":"article","is_retracted":false,"cited_by_count":2,
 "authorships":[{"author":{"display_name":"Gianni Barcaccia"}},{"author":{"display_name":"Nicola Rambaldi Migliore"}},
   {"author":{"display_name":"Giovanni Gabelli"}},{"author":{"display_name":"Alessandro Achilli"}}],
 "primary_location":{"landing_page_url":"https://doi.org/10.1038/s41598-026-60684-7","pdf_url":"https://www.nature.com/articles/s41598-026-60684-7.pdf",
   "source":{"display_name":"Scientific Reports"}},
 "open_access":{"is_oa":true,"oa_url":"https://www.nature.com/articles/s41598-026-60684-7.pdf"},
 "abstract_inverted_index":{"The":[0],"Shroud":[1],"carries":[2],"DNA":[3],"of":[4],"many":[5],"origins.":[6]}},
{"id":"https://openalex.org/W2","doi":null,"display_name":"A withdrawn study","publication_year":2020,"publication_date":"",
 "type":"preprint","is_retracted":true,"cited_by_count":0,"authorships":[],
 "primary_location":{"landing_page_url":"https://example.org/paper","source":null},"open_access":{"is_oa":false,"oa_url":null},
 "abstract_inverted_index":null},
{"id":"","doi":"","display_name":"Nothing to open","publication_year":2021,"authorships":[],"primary_location":null,
 "open_access":{"is_oa":false},"abstract_inverted_index":null}
]}`

func TestOpenAlexSearch(t *testing.T) {
	var got *http.Request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r
		_, _ = w.Write([]byte(openAlexAnswer))
	}))
	defer srv.Close()

	res, err := NewOpenAlexProvider("", srv.URL).Search(context.Background(), `"Shroud of Turin" DNA site:nature.com`, Options{MaxResults: 5})
	if err != nil {
		t.Fatal(err)
	}
	q := got.URL.Query()
	if got.URL.Path != "/works" || q.Get("search") != `"Shroud of Turin" DNA` || q.Get("per-page") != "5" || q.Get("select") == "" {
		t.Errorf("request: %s", got.URL.String())
	}
	if q.Has("api_key") || got.Header.Get("User-Agent") != "Vedetta" {
		t.Errorf("no key and a plain name expected: %s %q", got.URL.String(), got.Header.Get("User-Agent"))
	}
	if len(res) != 2 {
		t.Fatalf("want 2 results (the third has no address), got %d: %+v", len(res), res)
	}

	p := res[0]
	if p.Title != "DNA signatures preserved in the official 1978 sample collection of the Shroud of Turin" ||
		p.URL != "https://doi.org/10.1038/s41598-026-60684-7" || p.Engine != "openalex" {
		t.Errorf("first: %+v", p)
	}
	for _, want := range []string{
		"Authors: Gianni Barcaccia, Nicola Rambaldi Migliore, Giovanni Gabelli et al.",
		"Published: 2026-07-09", "In: Scientific Reports", "Cited by: 2",
		"Free full text: https://www.nature.com/articles/s41598-026-60684-7.pdf",
		"Abstract: The Shroud carries DNA of many origins.",
	} {
		if !strings.Contains(p.Content, want) {
			t.Errorf("preview misses %q:\n%s", want, p.Content)
		}
	}
	if strings.Contains(p.Content, "RETRACTED") || strings.Contains(p.Content, "Type:") {
		t.Errorf("an article in good standing: %s", p.Content)
	}

	w := res[1]
	if w.URL != "https://example.org/paper" || !strings.Contains(w.Content, "RETRACTED") ||
		!strings.Contains(w.Content, "Published: 2020") || !strings.Contains(w.Content, "Type: preprint") ||
		strings.Contains(w.Content, "Free full text") || strings.Contains(w.Content, "Abstract") {
		t.Errorf("retracted: %+v", w)
	}
}

func TestOpenAlexKeyAndErrors(t *testing.T) {
	status := http.StatusOK
	var key string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key = r.URL.Query().Get("api_key")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"results":[]}`))
	}))
	defer srv.Close()
	o := NewOpenAlexProvider(" k123 ", srv.URL)
	if _, err := o.Search(context.Background(), "x", Options{}); err != nil || key != "k123" {
		t.Errorf("key: %q, %v", key, err)
	}
	status = http.StatusTooManyRequests
	if _, err := o.Search(context.Background(), "x", Options{}); !errors.Is(err, ErrQuotaExhausted) {
		t.Errorf("429: %v", err)
	}
	status = http.StatusInternalServerError
	if _, err := o.Search(context.Background(), "x", Options{}); err == nil {
		t.Error("500 must be an error")
	}
	if _, err := o.Search(context.Background(), " site:a.org ", Options{}); err == nil {
		t.Error("an empty query must be an error")
	}
}

func TestOpenAlexAbstractCut(t *testing.T) {
	idx := map[string][]int{}
	for i := 0; i < 400; i++ {
		idx["parola"] = append(idx["parola"], i)
	}
	a := openAlexAbstract(idx)
	if len([]rune(a)) > openAlexAbstractMax+2 || !strings.HasSuffix(a, " …") || strings.Contains(a, "parol …") {
		t.Errorf("cut: %d runes, %q", len([]rune(a)), a[len(a)-20:])
	}
	if openAlexAbstract(nil) != "" {
		t.Error("no abstract, no text")
	}
}

type papersStub struct {
	name  string
	res   []Result
	err   error
	calls int
}

func (s *papersStub) Name() string { return s.name }
func (s *papersStub) Search(context.Context, string, Options) ([]Result, error) {
	s.calls++
	return s.res, s.err
}

func TestPapersProviderFallback(t *testing.T) {
	ok := []Result{{Title: "t", URL: "https://a.org"}}
	cases := []struct {
		name        string
		primary     *papersStub
		backup      *papersStub
		want        int
		wantErr     bool
		backupAsked bool
	}{
		{"openalex answers", &papersStub{name: "openalex", res: ok}, &papersStub{name: "europepmc", res: ok}, 1, false, false},
		{"openalex fails", &papersStub{name: "openalex", err: ErrQuotaExhausted}, &papersStub{name: "europepmc", res: ok}, 1, false, true},
		{"openalex finds nothing", &papersStub{name: "openalex"}, &papersStub{name: "europepmc", res: ok}, 1, false, true},
		{"both fail", &papersStub{name: "openalex", err: ErrQuotaExhausted}, &papersStub{name: "europepmc", err: errors.New("down")}, 0, true, true},
		{"both empty", &papersStub{name: "openalex"}, &papersStub{name: "europepmc"}, 0, false, true},
	}
	for _, c := range cases {
		res, err := NewPapersProviderWith(c.primary, c.backup).Search(context.Background(), "q", Options{})
		if len(res) != c.want || (err != nil) != c.wantErr || (c.backup.calls > 0) != c.backupAsked {
			t.Errorf("%s: %d results, err %v, backup asked %d times", c.name, len(res), err, c.backup.calls)
		}
	}
}
