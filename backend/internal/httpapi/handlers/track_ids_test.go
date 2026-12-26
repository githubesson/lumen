package handlers

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"

	"github.com/githubesson/lumen/internal/library"
)

func TestTrackListResponseIDs(t *testing.T) {
	id := uuid.New()
	dbID := id.String()
	for _, tc := range []struct {
		source                         string
		canonical                      bool
		wantID, wantDBID, wantSourceID string
	}{
		{"", false, dbID, "", dbID},
		{"local", true, "local:" + dbID, dbID, dbID},
		{"tidal", false, dbID, dbID, "54321"},
		{"tidal", true, "tidal:54321", dbID, "54321"},
	} {
		got := makeTrackListItemResp(library.TrackListItem{ID: id, Source: tc.source, ExternalID: "54321"}, true, tc.canonical)
		if got.ID != tc.wantID || got.DBTrackID != tc.wantDBID || got.SourceID != tc.wantSourceID {
			t.Errorf("source=%q canonical=%t: %+v", tc.source, tc.canonical, got)
		}
	}
}

func TestBrowseTrackCoverHint(t *testing.T) {
	album := uuid.New()
	single := library.TrackListItem{ID: uuid.New(), Source: "local"}
	rows := trackListItems([]library.TrackListItem{
		single,
		{Source: "local", AlbumID: &album},
		{Source: "local", CoverURL: "/api/covers/remote?url=art"},
		{Source: "tidal", ExternalID: "123"},
		{}, // no source, even though the response defaults to local
	}, map[uuid.UUID]struct{}{single.ID: {}})
	// A partial row can look identical to a coverless browse result.
	rows = append(rows, makeTrackListItemResp(single, false, true))
	data, err := json.Marshal(rows)
	if err != nil {
		t.Fatal(err)
	}
	var got []map[string]any
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	// A queued song can gain art after this response. Its player must
	// still be able to look up the current cover through the track ID.
	if _, ok := got[0]["has_cover"]; ok {
		t.Fatalf("browse hint leaked into playback metadata: %v", got[0])
	}
	if got[0]["skip_list_cover"] != true || got[0]["favorited"] != true {
		t.Fatalf("local single = %v", got[0])
	}
	for _, row := range got[1:] {
		if _, ok := row["skip_list_cover"]; ok {
			t.Errorf("expected unknown cover status for %v", row)
		}
	}
}

func BenchmarkLocalTrackListResponse(b *testing.B) {
	item := library.TrackListItem{ID: uuid.New(), Source: "local"}
	b.ReportAllocs()
	for b.Loop() {
		_ = makeTrackListItemResp(item, false, true)
	}
}
