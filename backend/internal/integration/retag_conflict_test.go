package integration

import (
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestRemoveRootRetaggedStreamConflict(t *testing.T) {
	for _, conflict := range []string{"deleted owner", "two promotions"} {
		t.Run(conflict, func(t *testing.T) {
			m := newMovedLibrary(t)
			remove := removalRequest(t, m)
			setHash := wholeFileFFmpeg(t)
			setHash("")
			pair := func(name string) uuid.UUID {
				t.Helper()
				original, copyPath := filepath.Join(m.extra, name+".ogg"), filepath.Join(m.primary, name+".ogg")
				m.writeWholeFile(original, name)
				id := m.ingest(original)
				m.writeWholeFile(copyPath, name)
				if m.ingest(copyPath) != id {
					t.Fatal("duplicate did not record an alias")
				}
				m.writeWholeFile(copyPath, name+" retagged")
				return id
			}
			stream := strings.ReplaceAll(uuid.NewString()+uuid.NewString(), "-", "")
			first := pair("first")
			var second uuid.UUID
			if conflict == "deleted owner" {
				setHash(stream)
				path := filepath.Join(m.primary, "old.ogg")
				m.writeWholeFile(path, "old")
				second = m.ingest(path)
				m.exec("UPDATE tracks SET deleted_at = NOW() WHERE id = $1", second)
			} else {
				second = pair("second")
				setHash(stream)
			}
			m.love(first)
			m.love(second)

			state := func() string {
				t.Helper()
				var rows string
				if err := m.pool.QueryRow(m.ctx, `
					SELECT jsonb_agg(jsonb_build_array(t, a, f) ORDER BY t.id, a.id, f.file_sha256)::text
					FROM tracks t LEFT JOIN track_aliases a ON a.track_id = t.id
					LEFT JOIN track_audio_files f ON f.track_id = t.id
					WHERE t.id IN ($1, $2)`, first, second).Scan(&rows); err != nil {
					t.Fatal(err)
				}
				return rows
			}
			before := state()
			remove(http.StatusConflict)
			if state() != before {
				t.Fatal("failed removal changed a track, alias or file mapping")
			}
			m.wantRefs(first, loved)
			m.wantRefs(second, loved)

			m.exec("DELETE FROM tracks WHERE id = $1", second)
			remove(http.StatusOK)
			m.wantOnly(first, filepath.Join(m.primary, "first.ogg"))
		})
	}
}
