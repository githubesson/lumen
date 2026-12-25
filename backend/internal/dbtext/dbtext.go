package dbtext

import (
	"strings"
	"unicode/utf8"
)

const (
	replacement = "\uFFFD"
	ellipsis    = "…"
)

// Valid reports whether s can be stored in a PostgreSQL text column as-is:
// valid UTF-8 with no NUL bytes. NUL is valid UTF-8 but PostgreSQL rejects
// it in text values (SQLSTATE 22021).
func Valid(s string) bool {
	return utf8.ValidString(s) && !strings.ContainsRune(s, 0)
}

// Clean returns a string safe for PostgreSQL text parameters: invalid UTF-8
// is replaced with U+FFFD and NUL bytes are dropped.
func Clean(s string) string {
	if Valid(s) {
		return s
	}
	if !utf8.ValidString(s) {
		s = strings.ToValidUTF8(s, replacement)
	}
	return strings.ReplaceAll(s, "\x00", "")
}

// maxNameBytes keeps a name within what Postgres can index: a B-tree entry
// holds 2,704 bytes, and lower-casing can make a name half as long again.
const maxNameBytes = 1500

// Name is Clean for the titles and names that have an index of their own
// (artists, albums, tracks). One that is too long for it is cut short, as the
// row couldn't be saved otherwise.
func Name(s string) string {
	s = Clean(s)
	if len(s) <= maxNameBytes {
		return s
	}
	end := maxNameBytes - len(ellipsis)
	for !utf8.RuneStart(s[end]) {
		end--
	}
	return strings.TrimRight(s[:end], " ") + ellipsis
}
