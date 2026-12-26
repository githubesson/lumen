package handlers

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
)

// contentTag is the ETag of a JSON answer: the hash of its bytes, so a client
// told "not modified" holds exactly what it would have been sent.
func contentTag(v any) (data []byte, tag string, err error) {
	data, err = json.Marshal(v)
	return data, `"` + digest(data) + `"`, err
}

func digest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// strongTag undoes what a compressing proxy does to an ETag.
func strongTag(tag string) string {
	return strings.TrimPrefix(strings.TrimSpace(tag), "W/")
}

// clientHas reports whether tag is one the client says it has: "*" for any, or
// a list to read tag by tag, since what's between a tag's quotes may have
// commas.
func clientHas(r *http.Request, tag string) bool {
	sent := strings.TrimSpace(r.Header.Get("If-None-Match"))
	if sent == "*" {
		return true
	}
	for {
		sent = strings.TrimPrefix(strings.TrimLeft(sent, ", \t"), "W/")
		opaque, isTag := strings.CutPrefix(sent, `"`)
		end := strings.IndexByte(opaque, '"')
		if !isTag || end < 0 {
			return false
		}
		if `"`+opaque[:end+1] == tag {
			return true
		}
		sent = opaque[end+1:]
	}
}

// notModified labels the answer with tag, and is all of it (a 304) for a
// client that has it already.
func notModified(w http.ResponseWriter, r *http.Request, tag string) bool {
	w.Header().Set("ETag", tag)
	w.Header().Set("Cache-Control", "private, no-cache")
	if !clientHas(r, tag) {
		return false
	}
	w.WriteHeader(http.StatusNotModified)
	return true
}

// writeTagged answers with v and its contentTag, or a 304. It reports whether
// the response body was written successfully.
func writeTagged(w http.ResponseWriter, r *http.Request, v any) bool {
	data, tag, err := contentTag(v)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return false
	}
	if notModified(w, r, tag) {
		return false
	}
	// Report success only for the full representation. A client receiving
	// just an update has the rows and their covers already.
	type updateWriter interface {
		writeUpdate(*http.Request, any, string) bool
	}
	if updates, ok := w.(updateWriter); ok && updates.writeUpdate(r, v, tag) {
		return false
	}
	return writeJSONBytes(w, data)
}

func writeJSONBytes(w http.ResponseWriter, data []byte) bool {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, err := w.Write(data)
	return err == nil
}

// versionTag is the ETag of an answer known by the version of the data it
// shows rather than by its bytes. The same data can look different from
// another build of the server, so the build is part of it.
func versionTag(version string) string {
	return `"` + digest([]byte(buildID()+version)) + `"`
}

// buildID is the hash of the running executable: a restart keeps it and an
// update changes it. If that can't be read, no tag outlives the process.
var buildID = sync.OnceValue(func() string {
	if path, err := os.Executable(); err == nil {
		if file, err := os.Open(path); err == nil {
			defer file.Close()
			hash := sha256.New()
			if _, err := io.Copy(hash, file); err == nil {
				return string(hash.Sum(nil))
			}
		}
	}
	return rand.Text()
})
