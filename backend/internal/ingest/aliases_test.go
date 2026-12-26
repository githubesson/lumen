package ingest

import (
	"strconv"
	"testing"
)

func TestKnownAliasesStayBounded(t *testing.T) {
	var c aliasCache
	for i := range maxKnownAliases + 100 {
		path := strconv.Itoa(i)
		a := &knownAlias{}
		c.set(path, a)
		if len(c.files) > maxKnownAliases || c.get(path) != a {
			t.Fatalf("after adding %s: %d entries, newest present: %v", path, len(c.files), c.get(path) == a)
		}
	}
}
