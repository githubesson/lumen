package ingest

import "encoding/hex"

// coverKey is the storage key of a cover whose bytes have the given SHA-256.
func coverKey(sum []byte) string {
	return "covers/" + hex.EncodeToString(sum)[:32] + ".jpg"
}
