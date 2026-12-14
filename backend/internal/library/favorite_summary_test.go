package library

import (
	"crypto/sha256"
	"slices"
	"testing"

	"github.com/google/uuid"
)

func TestFavoriteShelfStableAndBounded(t *testing.T) {
	ids := make([]uuid.UUID, 5000)
	for i := range ids {
		ids[i] = uuid.UUID{byte(i), byte(i >> 8)}
	}
	selectShelf := func(ids []uuid.UUID, seed string) []shelfEntry {
		var shelf []shelfEntry
		salt := sha256.Sum256([]byte(seed))
		for _, id := range ids {
			shelf = addToShelf(shelf, salt, id)
		}
		return shelf
	}
	sample := selectShelf(ids, "today")
	if len(sample) != 12 || slices.Equal(sample, selectShelf(ids, "tomorrow")) {
		t.Fatal("shelf size or seed ignored")
	}
	slices.Reverse(ids)
	if !slices.Equal(sample, selectShelf(ids, "today")) {
		t.Fatal("shelf depends on list order")
	}
	remaining := slices.DeleteFunc(ids, func(id uuid.UUID) bool { return id == sample[4].id })
	after := selectShelf(remaining, "today")
	if !slices.Equal(after[:4], sample[:4]) || !slices.Equal(after[4:11], sample[5:]) {
		t.Fatal("an edit changed unrelated covers")
	}
}
