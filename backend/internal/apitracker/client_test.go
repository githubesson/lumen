package apitracker

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

func TestExtractTrackerIDAndBaseURL(t *testing.T) {
	raw := "https://trackers.musicfiles.su/api/v1/trackers/42/entries?limit=50"
	if got := ExtractTrackerID(raw); got != 42 {
		t.Fatalf("tracker id = %d, want 42", got)
	}
	if got := ExtractBaseURL(raw); got != "https://trackers.musicfiles.su/api" {
		t.Fatalf("base url = %q", got)
	}
	if got := NormalizeBaseURL(raw); got != "https://trackers.musicfiles.su/api" {
		t.Fatalf("normalized base url = %q", got)
	}
}

func TestFetchEntriesPagesUntilComplete(t *testing.T) {
	var offsets []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/trackers/7/entries":
			offsets = append(offsets, r.URL.Query().Get("offset"))
			offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
			items := []Entry{}
			if offset == 0 {
				for i := 0; i < 500; i++ {
					items = append(items, Entry{ID: int64(i + 1), Links: []string{"https://example.com/a.mp3"}})
				}
			} else {
				items = append(items, Entry{ID: 501, Links: []string{"https://example.com/b.mp3"}})
			}
			_ = json.NewEncoder(w).Encode(entriesPage{
				Items:  items,
				Limit:  500,
				Offset: offset,
				Total:  501,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := NewClient(srv.URL + "/api")
	// The production client refuses loopback; talk to the test server directly.
	client.HTTP = srv.Client()
	entries, err := client.FetchEntries(context.Background(), 7)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 501 {
		t.Fatalf("len(entries) = %d, want 501", len(entries))
	}
	if len(offsets) != 2 || offsets[0] != "0" || offsets[1] != "500" {
		t.Fatalf("offsets = %#v, want [0 500]", offsets)
	}
}

func TestFetchErasAndEraImage(t *testing.T) {
	imageBytes := []byte{0x89, 'P', 'N', 'G'}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/trackers/7/eras":
			_ = json.NewEncoder(w).Encode(erasPage{
				Items: []Era{{
					Era:      "Working On Dying",
					EraKey:   "working on dying",
					ImageID:  12,
					ImageURL: "/api/v1/era-images/12",
				}},
				Total: 1,
			})
		case "/api/v1/era-images/12":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(imageBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := NewClient(srv.URL + "/api")
	// The production client refuses loopback; talk to the test server directly.
	client.HTTP = srv.Client()
	eras, err := client.FetchEras(context.Background(), 7)
	if err != nil {
		t.Fatal(err)
	}
	if len(eras) != 1 || eras[0].ImageID != 12 || eras[0].EraKey != "working on dying" {
		t.Fatalf("unexpected eras: %#v", eras)
	}
	data, contentType, err := client.FetchEraImage(context.Background(), 12)
	if err != nil {
		t.Fatal(err)
	}
	if contentType != "image/png" || string(data) != string(imageBytes) {
		t.Fatalf("unexpected image response type=%q data=%#v", contentType, data)
	}
}

func TestDefaultClientRefusesLoopback(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("loopback server was reached: %s", r.URL)
	}))
	defer srv.Close()

	client := NewClient(srv.URL + "/api")
	if _, err := client.FetchEras(context.Background(), 7); err == nil {
		t.Fatal("expected the default client to refuse a loopback tracker API")
	}
}

func TestFetchEntriesRespectsProviderPageSize(t *testing.T) {
	for _, tc := range []struct {
		name         string
		limit, total int
	}{
		{"total despite short page", 500, 5},
		{"smaller page without total", 2, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
				page := entriesPage{Limit: tc.limit, Total: tc.total, Offset: offset}
				for i := offset; i < min(offset+2, 5); i++ {
					page.Items = append(page.Items, Entry{ID: int64(i + 1)})
				}
				_ = json.NewEncoder(w).Encode(page)
			}))
			defer srv.Close()
			c := &Client{BaseURL: srv.URL, HTTP: srv.Client()}
			got, err := c.FetchEntries(t.Context(), 7)
			if err != nil || len(got) != 5 || got[4].ID != 5 {
				t.Fatalf("received %d entries, err = %v", len(got), err)
			}
		})
	}
}

func TestFetchEntriesKeepsFirstPageWhenNextRequestFails(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("offset") {
		case "0":
			_ = json.NewEncoder(w).Encode(entriesPage{Total: 5, Limit: 500, Items: []Entry{{ID: 11}, {ID: 12}}})
		case "2":
			http.Error(w, "try again", http.StatusServiceUnavailable)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c := &Client{BaseURL: srv.URL, HTTP: srv.Client()}
	got, err := c.FetchEntries(t.Context(), 7)
	if err == nil || !strings.Contains(err.Error(), "503") {
		t.Fatalf("expected the second page's HTTP 503, got %v", err)
	}
	if len(got) != 2 || got[0].ID != 11 || got[1].ID != 12 {
		t.Fatalf("expected entries 11 and 12, got %+v", got)
	}
}

func TestFetchEntriesStopsOnMissingProgress(t *testing.T) {
	for _, page := range []entriesPage{
		{Total: 7},
		{Total: 7, Items: []Entry{{ID: 1}}},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(page)
		}))
		c := &Client{BaseURL: srv.URL, HTTP: srv.Client()}
		got, err := c.FetchEntries(t.Context(), 7)
		srv.Close()
		if err == nil || got != nil {
			t.Errorf("accepted a stalled page with %d entries", len(got))
		}
	}
}

func TestFetchEntriesUnknownTotalAtCap(t *testing.T) {
	// Keep the response small even at the real limit.
	fullPage := `{"items":[` + strings.Repeat("{},", 499) + `{}]}`
	for _, total := range []int{maxTrackerEntries, maxTrackerEntries + 1} {
		c := &Client{HTTP: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
			body := fullPage
			if offset >= total {
				body = `{"items":[]}`
			} else if offset == maxTrackerEntries {
				body = `{"items":[{}]}`
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
		})}}
		got, err := c.FetchEntries(t.Context(), 7)
		if total == maxTrackerEntries && (err != nil || len(got) != total) {
			t.Errorf("at limit got %d entries, err = %v", len(got), err)
		}
		if total > maxTrackerEntries && (err == nil || got != nil) {
			t.Errorf("over limit got %d entries, err = %v", len(got), err)
		}
	}
}
