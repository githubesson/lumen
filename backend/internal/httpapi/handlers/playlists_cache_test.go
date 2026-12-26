package handlers

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestPlaylistTracksValidator(t *testing.T) {
	rows := tracksResp{Tracks: []trackItem{{TrackID: "track", Title: "Original"}}}
	request := httptest.NewRequest(http.MethodGet, "/", nil)
	first := httptest.NewRecorder()
	writeTagged(first, request, rows)
	request.Header.Set("If-None-Match", first.Header().Get("ETag"))
	unchanged := httptest.NewRecorder()
	writeTagged(unchanged, request, rows)
	if unchanged.Code != http.StatusNotModified || unchanged.Body.Len() != 0 {
		t.Fatalf("unchanged rows: status %d, body %q", unchanged.Code, unchanged.Body.String())
	}
	rows.Tracks[0].Title = "Edited"
	edited := httptest.NewRecorder()
	writeTagged(edited, request, rows)
	if edited.Code != http.StatusOK || edited.Header().Get("ETag") == first.Header().Get("ETag") {
		t.Fatal("track metadata changes must invalidate the response")
	}
}

func TestClientHas(t *testing.T) {
	for _, test := range []struct {
		sent string
		want bool
	}{
		{`"tag"`, true},
		{`W/"tag"`, true},
		{`"old", W/"tag"`, true},
		{`"old","tag","older"`, true},
		{`*`, true},
		{``, false},
		{`"old"`, false},
		{`tag`, false},
		// Commas belong to a tag as much as anything between its quotes.
		{`"old,*,tag"`, false},
		{`"old,", "tag"`, true},
		{`"old, W/"`, false},
		{`"old", *`, false},
		{`"tag`, false},
	} {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.Header.Set("If-None-Match", test.sent)
		if got := clientHas(r, `"tag"`); got != test.want {
			t.Errorf("If-None-Match: %s has it: %t, want %t", test.sent, got, test.want)
		}
	}
}

func TestClientHasMultipleFields(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.Header.Add("If-None-Match", `"old,tag"`)
	r.Header.Add("If-None-Match", `W/"current"`)
	if !clientHas(r, `"current"`) || clientHas(r, `"tag"`) {
		t.Fatal("expected a match in the second header field while preserving a quoted comma in the first")
	}
}
