// Package downloadfile installs remote media while preserving existing files.
package downloadfile

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

func nextAvailablePath(target string) string {
	if _, err := os.Stat(target); errors.Is(err, os.ErrNotExist) {
		return target
	}
	ext := filepath.Ext(target)
	base := strings.TrimSuffix(target, ext)
	for i := 1; i < 10000; i++ {
		cand := fmt.Sprintf("%s-%d%s", base, i, ext)
		if _, err := os.Stat(cand); errors.Is(err, os.ErrNotExist) {
			return cand
		}
	}
	return fmt.Sprintf("%s-%d%s", base, time.Now().UnixNano(), ext)
}

func NonEmpty(p string) bool {
	info, err := os.Stat(p)
	return err == nil && info.Mode().IsRegular() && info.Size() > 0
}

func pathExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func isReadOnlyDestinationError(err error) bool {
	if err == nil {
		return false
	}
	if os.IsPermission(err) {
		return true
	}
	return strings.Contains(strings.ToLower(err.Error()), "read-only file system")
}

func InstallNoOverwrite(tmpPath, target string) (string, error) {
	return installBeside(tmpPath, target, target)
}

// installBeside is InstallNoOverwrite stepping, when target is taken, to the
// next free "-N" name counted from name, which target was derived from.
func installBeside(tmpPath, target, name string) (string, error) {
	for i := 0; i < 10000; i++ {
		if err := os.Link(tmpPath, target); err == nil {
			_ = os.Remove(tmpPath)
			return target, nil
		} else if os.IsExist(err) {
			target = nextAvailablePath(name)
			continue
		}

		// Some filesystems disallow hard links. Fall back to an O_EXCL copy,
		// preserving the same no-overwrite guarantee.
		out, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if os.IsExist(err) {
			target = nextAvailablePath(name)
			continue
		}
		if err != nil {
			return target, err
		}
		in, err := os.Open(tmpPath)
		if err != nil {
			out.Close()
			_ = os.Remove(target)
			return target, err
		}
		_, copyErr := io.Copy(out, in)
		closeErr := out.Close()
		in.Close()
		if copyErr != nil {
			_ = os.Remove(target)
			return target, copyErr
		}
		if closeErr != nil {
			_ = os.Remove(target)
			return target, closeErr
		}
		_ = os.Remove(tmpPath)
		return target, nil
	}
	return target, fmt.Errorf("could not find an available target path")
}

// MaxFileBytes caps a single downloaded file. Remote sources (tracker links,
// ArtistGrid) are third-party controlled; without a cap one link serving an
// endless body fills the music volume before the per-file timeout fires.
// It is a variable only so tests can lower it.
var MaxFileBytes int64 = 4 << 30

// ErrTooLarge reports a download that exceeded MaxFileBytes.
var ErrTooLarge = errors.New("download exceeds size limit")

// SkipError marks an input or destination that should be recorded as skipped.
type SkipError struct{ Reason string }

func (e SkipError) Error() string { return e.Reason }

const (
	readOnlyReason = "destination is read-only"
	// SkippedHost is the reason recorded for a link on a host the scanners
	// never download from (sourceurl.ShouldSkipURL).
	SkippedHost = "skipped host"
	// unsupportedReason leads the reason for a file ingest can't read. It was
	// recorded alone before the reason named the extension.
	unsupportedReason = "unsupported file extension"
)

// UnsupportedExtension skips a file ingest can't read, naming its extension.
func UnsupportedExtension(name string) SkipError {
	ext := filepath.Ext(name)
	if ext == "" {
		return SkipError{Reason: "no file extension"}
	}
	return SkipError{Reason: fmt.Sprintf("%s %q", unsupportedReason, ext)}
}

// SkipFinal reports whether a link recorded as skipped for reason should stay
// skipped on later scans rather than be resolved and requested again. Only a
// reason about the link that still holds stands: a skipped host, and an
// extension supported (ingest.IsSupported) still rejects. Anything else gets
// another look: it may have been about our side, which changes (our disk, the
// download policy, the formats ingest reads, how a name is picked), or about
// one response, such as a page served without a file name.
func SkipFinal(reason string, supported func(name string) bool) bool {
	if reason == SkippedHost {
		return true
	}
	quoted, ok := strings.CutPrefix(reason, unsupportedReason+" ")
	if !ok {
		return false
	}
	ext, err := strconv.Unquote(quoted)
	return err == nil && ext != "" && !supported(ext)
}

// Save installs a downloaded body without overwriting another file. An
// existing non-empty file at target is reused, unless it is a web page, which
// no download meant to save: a host's page saved under a song's name by an
// older scan (a pixeldrain link before pixeldrain support) is left alone and
// the body goes to a "-N" name beside it. Past such a page, a "-N" copy
// holding exactly the body's bytes is reused, so fetching the name again
// doesn't pile up copies. Empty targets are preserved under their name.
// The returned path is also meaningful on failure for download history.
func Save(body io.Reader, target string) (filePath string, existing bool, err error) {
	return save(body, target, true)
}

// SaveNew is Save for callers that cannot tell whether a file already at the
// target holds the same media: it always writes the body, moving to a free
// "-N" name when the target is taken.
func SaveNew(body io.Reader, target string) (string, error) {
	path, _, err := save(body, target, false)
	return path, err
}

func save(body io.Reader, target string, reuse bool) (filePath string, existing bool, err error) {
	if reuse && reusable(target) {
		return target, true, nil
	}
	name := target
	if pathExists(target) {
		target = nextAvailablePath(target)
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return target, false, destinationError(err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(target), "."+filepath.Base(target)+".*.part")
	if err != nil {
		return target, false, destinationError(err)
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	n, err := io.Copy(tmp, io.LimitReader(body, MaxFileBytes+1))
	if err != nil {
		tmp.Close()
		return target, false, err
	}
	if n > MaxFileBytes {
		tmp.Close()
		return target, false, ErrTooLarge
	}
	if err := tmp.Close(); err != nil {
		return target, false, err
	}
	byName := reuse
	if reuse && isPage(name) {
		if dup, ok := copyBeside(name, tmpPath); ok {
			return dup, true, nil
		}
		// Every "-N" up to the first free one was just compared: one that
		// appeared at target meanwhile holds something else. The next free
		// name counts from name, where a later walk looks.
		byName = false
	}
	if byName && reusable(target) {
		return target, true, nil
	}
	// A target taken meanwhile sends the body to the next free name.
	target, err = installBeside(tmpPath, target, name)
	return target, false, err
}

// reusable reports whether the file at path can stand for a download of the
// same name: it has content, and that content isn't a web page.
func reusable(path string) bool {
	return NonEmpty(path) && !isPage(path)
}

// copyBeside finds the "-N" copy beside name that holds the same bytes as the
// file at downloaded, looking up to the first free "-N" name, which is where
// the download would go otherwise.
func copyBeside(name, downloaded string) (string, bool) {
	ext := filepath.Ext(name)
	base := strings.TrimSuffix(name, ext)
	for i := 1; i < 10000; i++ {
		cand := fmt.Sprintf("%s-%d%s", base, i, ext)
		if !pathExists(cand) {
			return "", false
		}
		if sameContent(cand, downloaded) {
			return cand, true
		}
	}
	return "", false
}

// sameContent reports whether the regular files at a and b hold the same
// bytes.
func sameContent(a, b string) bool {
	ia, err := os.Stat(a)
	if err != nil || !ia.Mode().IsRegular() {
		return false
	}
	ib, err := os.Stat(b)
	if err != nil || ia.Size() != ib.Size() {
		return false
	}
	fa, err := os.Open(a)
	if err != nil {
		return false
	}
	defer fa.Close()
	fb, err := os.Open(b)
	if err != nil {
		return false
	}
	defer fb.Close()
	bufA, bufB := make([]byte, 64<<10), make([]byte, 64<<10)
	for {
		na, errA := io.ReadFull(fa, bufA)
		nb, errB := io.ReadFull(fb, bufB)
		if na != nb || !bytes.Equal(bufA[:na], bufB[:nb]) {
			return false
		}
		doneA := errA == io.EOF || errA == io.ErrUnexpectedEOF
		doneB := errB == io.EOF || errB == io.ErrUnexpectedEOF
		if doneA || doneB {
			return doneA && doneB
		}
		if errA != nil || errB != nil {
			return false
		}
	}
}

// isPage reports whether the file at path is a web page. One that can't be
// read isn't known to be.
func isPage(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	head := make([]byte, 512)
	n, _ := io.ReadFull(f, head)
	return strings.HasPrefix(http.DetectContentType(bytes.TrimPrefix(head[:n], []byte("\xef\xbb\xbf"))), "text/html")
}

func destinationError(err error) error {
	if isReadOnlyDestinationError(err) {
		return SkipError{Reason: readOnlyReason}
	}
	return err
}
