package search

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// OpenAlexProvider searches scholarly works through the OpenAlex API
// (openalex.org): works of every discipline, PubMed and arXiv included, with
// the abstract, the date, the journal and a free full text when there is one.
// It needs no key. Since 2026 the free budget without a key is shared by
// everyone on the same network address: about 100 searches a day (30/11/2026,
// $0.001 of a $0.10 daily budget each). A free key gives its owner $1 a day.
type OpenAlexProvider struct {
	baseURL    string
	apiKey     string
	httpClient *http.Client
}

// openAlexWork is the part of a work that Vedetta reads.
type openAlexWork struct {
	ID              string `json:"id"`
	DOI             string `json:"doi"`
	DisplayName     string `json:"display_name"`
	PublicationYear int    `json:"publication_year"`
	PublicationDate string `json:"publication_date"`
	Type            string `json:"type"`
	IsRetracted     bool   `json:"is_retracted"`
	CitedByCount    int    `json:"cited_by_count"`
	Authorships     []struct {
		Author struct {
			DisplayName string `json:"display_name"`
		} `json:"author"`
	} `json:"authorships"`
	PrimaryLocation *struct {
		LandingPageURL string `json:"landing_page_url"`
		PDFURL         string `json:"pdf_url"`
		Source         *struct {
			DisplayName string `json:"display_name"`
		} `json:"source"`
	} `json:"primary_location"`
	OpenAccess struct {
		IsOA  bool   `json:"is_oa"`
		OAURL string `json:"oa_url"`
	} `json:"open_access"`
	AbstractInvertedIndex map[string][]int `json:"abstract_inverted_index"`
}

type openAlexResponse struct {
	Results []openAlexWork `json:"results"`
}

// openAlexSelect asks only for the fields above: a smaller answer.
const openAlexSelect = "id,doi,display_name,publication_year,publication_date,type,is_retracted,cited_by_count," +
	"authorships,primary_location,open_access,abstract_inverted_index"

// openAlexAbstractMax keeps a result's preview about as long as a few search
// results: the model reads the paper itself with read.
const openAlexAbstractMax = 900

var htmlTagRe = regexp.MustCompile(`<[^>]+>`)

func NewOpenAlexProvider(apiKey string, customBaseURL ...string) *OpenAlexProvider {
	baseURL := "https://api.openalex.org"
	if len(customBaseURL) > 0 && customBaseURL[0] != "" {
		baseURL = strings.TrimRight(customBaseURL[0], "/")
	}
	return &OpenAlexProvider{baseURL: baseURL, apiKey: strings.TrimSpace(apiKey), httpClient: &http.Client{Timeout: 20 * time.Second}}
}

func (o *OpenAlexProvider) Name() string { return "openalex" }

func (o *OpenAlexProvider) Search(ctx context.Context, query string, opts Options) ([]Result, error) {
	q := strings.Join(strings.Fields(siteRegex.ReplaceAllString(query, " ")), " ") // OpenAlex has no site:
	if q == "" {
		return nil, fmt.Errorf("empty openalex query")
	}
	n := opts.MaxResults
	if n <= 0 {
		n = 8
	}
	if n > 25 {
		n = 25
	}
	v := url.Values{}
	v.Set("search", q)
	v.Set("per-page", strconv.Itoa(n))
	v.Set("select", openAlexSelect)
	if o.apiKey != "" {
		v.Set("api_key", o.apiKey)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, o.baseURL+"/works?"+v.Encode(), nil)
	if err != nil {
		return nil, fmt.Errorf("openalex request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "Vedetta")
	resp, err := o.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("openalex request failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusTooManyRequests {
		return nil, ErrQuotaExhausted
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("openalex returned status %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var data openAlexResponse
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		return nil, fmt.Errorf("openalex answer: %w", err)
	}
	var out []Result
	seen := map[string]bool{}
	for _, w := range data.Results {
		title := strings.TrimSpace(htmlTagRe.ReplaceAllString(w.DisplayName, ""))
		link := openAlexLink(w)
		if title == "" || link == "" || seen[link] {
			continue
		}
		seen[link] = true
		out = append(out, Result{Title: title, URL: link, Content: openAlexPreview(w, link), Engine: "openalex", Score: 1})
	}
	return out, nil
}

// openAlexLink is the address of a work: its DOI, else its page at the
// publisher, else its record at OpenAlex.
func openAlexLink(w openAlexWork) string {
	if d := strings.TrimSpace(w.DOI); d != "" {
		if !strings.HasPrefix(d, "http") {
			d = "https://doi.org/" + d
		}
		return d
	}
	if w.PrimaryLocation != nil && isHTTP(w.PrimaryLocation.LandingPageURL) {
		return w.PrimaryLocation.LandingPageURL
	}
	if isHTTP(w.ID) {
		return w.ID
	}
	return ""
}

func isHTTP(u string) bool {
	return strings.HasPrefix(u, "http://") || strings.HasPrefix(u, "https://")
}

// openAlexPreview is what the model sees of a work: who, when, where, how
// cited, a retraction, the free full text, and the start of the abstract.
func openAlexPreview(w openAlexWork, link string) string {
	var meta []string
	var names []string
	for _, a := range w.Authorships {
		if n := strings.TrimSpace(a.Author.DisplayName); n != "" {
			names = append(names, n)
		}
	}
	if len(names) > 3 {
		meta = append(meta, "Authors: "+strings.Join(names[:3], ", ")+" et al.")
	} else if len(names) > 0 {
		meta = append(meta, "Authors: "+strings.Join(names, ", "))
	}
	if d := strings.TrimSpace(w.PublicationDate); d != "" {
		meta = append(meta, "Published: "+d)
	} else if w.PublicationYear > 0 {
		meta = append(meta, "Published: "+strconv.Itoa(w.PublicationYear))
	}
	if w.PrimaryLocation != nil && w.PrimaryLocation.Source != nil && strings.TrimSpace(w.PrimaryLocation.Source.DisplayName) != "" {
		meta = append(meta, "In: "+strings.TrimSpace(w.PrimaryLocation.Source.DisplayName))
	}
	if w.Type != "" && w.Type != "article" {
		meta = append(meta, "Type: "+w.Type)
	}
	meta = append(meta, "Cited by: "+strconv.Itoa(w.CitedByCount))
	lines := []string{strings.Join(meta, " · ")}
	if w.IsRetracted {
		lines = append(lines, "RETRACTED: this work has been withdrawn.")
	}
	if free := strings.TrimSpace(w.OpenAccess.OAURL); isHTTP(free) && free != link {
		lines = append(lines, "Free full text: "+free)
	}
	if abs := openAlexAbstract(w.AbstractInvertedIndex); abs != "" {
		lines = append(lines, "Abstract: "+abs)
	}
	return strings.Join(lines, "\n")
}

// openAlexAbstract rebuilds the abstract, which OpenAlex gives as each word with
// its positions, and cuts it at a word near openAlexAbstractMax characters.
func openAlexAbstract(idx map[string][]int) string {
	if len(idx) == 0 {
		return ""
	}
	type word struct {
		pos int
		w   string
	}
	var words []word
	for w, ps := range idx {
		for _, p := range ps {
			words = append(words, word{p, w})
		}
	}
	sort.Slice(words, func(i, j int) bool { return words[i].pos < words[j].pos })
	var b strings.Builder
	for i, w := range words {
		if i > 0 {
			b.WriteByte(' ')
		}
		b.WriteString(w.w)
	}
	s := strings.TrimSpace(htmlTagRe.ReplaceAllString(b.String(), ""))
	if utf8.RuneCountInString(s) <= openAlexAbstractMax {
		return s
	}
	r := []rune(s)[:openAlexAbstractMax]
	cut := string(r)
	if i := strings.LastIndexByte(cut, ' '); i > openAlexAbstractMax/2 {
		cut = cut[:i]
	}
	return cut + " …"
}
