// Command pagedates reads pages with Vedetta's reader chain (http, then Jina, and
// the built-in PDF reader) and prints the dates each declares, for the count of
// docs/SPEC_DATA_DELLE_PAGINE.md §5.2: the same pages as the free count of
// 30/11/2026, read with the Go code this time.
//
//	pagedates URLS.txt OUT.jsonl
//
// One JSON line per page: url, served_by, published, modified, file (PDF dates),
// error. Sequential, half a second between pages. JINA_READER_URL, default
// http://localhost:3001. Pages already in OUT.jsonl are skipped, so it can resume.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"vedetta/internal/reader"
)

type line struct {
	URL       string `json:"url"`
	ServedBy  string `json:"served_by,omitempty"`
	Published string `json:"published,omitempty"`
	Modified  string `json:"modified,omitempty"`
	File      bool   `json:"file,omitempty"`
	Chars     int    `json:"chars,omitempty"`
	Error     string `json:"error,omitempty"`
	MS        int64  `json:"ms"`
}

func main() {
	if len(os.Args) != 3 {
		fmt.Fprintln(os.Stderr, "usage: pagedates URLS.txt OUT.jsonl")
		os.Exit(2)
	}
	urls, err := readLines(os.Args[1])
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	done := map[string]bool{}
	if prev, err := readLines(os.Args[2]); err == nil {
		for _, l := range prev {
			var x line
			if json.Unmarshal([]byte(l), &x) == nil {
				done[x.URL] = true
			}
		}
	}
	jina := os.Getenv("JINA_READER_URL")
	if jina == "" {
		jina = "http://localhost:3001"
	}
	r, err := reader.NewReader(reader.ReaderConfig{
		Providers:   []string{"http", "jina"},
		JinaBaseURL: jina,
		PDF:         &reader.PDFReaderConfig{MaxBytes: 50 << 20, Timeout: 60 * time.Second, Idle: 5 * time.Minute},
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	out, err := os.OpenFile(os.Args[2], os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	defer out.Close()
	enc := json.NewEncoder(out)
	for i, u := range urls {
		if done[u] {
			continue
		}
		start := time.Now()
		ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
		doc, err := r.Read(ctx, u)
		cancel()
		res := line{URL: u, MS: time.Since(start).Milliseconds()}
		if err != nil {
			res.Error = err.Error()
		}
		if doc != nil {
			d := doc.Dates()
			res.ServedBy = doc.Metadata["source_type"]
			if res.ServedBy == "" {
				res.ServedBy = "jina"
			}
			if !d.Published.IsZero() {
				res.Published = d.Published.Format(time.DateOnly)
			}
			if !d.Modified.IsZero() {
				res.Modified = d.Modified.Format(time.DateOnly)
			}
			res.File = d.File
			res.Chars = len(strings.TrimSpace(doc.Content))
		}
		_ = enc.Encode(res)
		fmt.Printf("%d/%d %s %s %s %s\n", i+1, len(urls), res.ServedBy, res.Published, res.Modified, u)
		time.Sleep(500 * time.Millisecond)
	}
}

func readLines(path string) ([]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []string
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		if s := strings.TrimSpace(sc.Text()); s != "" {
			out = append(out, s)
		}
	}
	return out, sc.Err()
}
