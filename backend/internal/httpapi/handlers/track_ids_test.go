package handlers

import (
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

func BenchmarkLocalTrackListResponse(b *testing.B) {
	item := library.TrackListItem{ID: uuid.New(), Source: "local"}
	b.ReportAllocs()
	for b.Loop() {
		_ = makeTrackListItemResp(item, false, true)
	}
}
