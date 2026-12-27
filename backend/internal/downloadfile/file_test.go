package downloadfile

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"
)

func TestInstallNoOverwriteKeepsExistingFile(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "snippet.mov")
	tmp := filepath.Join(dir, ".snippet.mov.part")

	if err := os.WriteFile(target, []byte("existing"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tmp, []byte("new"), 0o644); err != nil {
		t.Fatal(err)
	}

	written, err := InstallNoOverwrite(tmp, target)
	if err != nil {
		t.Fatal(err)
	}
	if written == target {
		t.Fatalf("expected alternate path, got original target")
	}
	gotExisting, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if string(gotExisting) != "existing" {
		t.Fatalf("existing target was replaced: %q", gotExisting)
	}
	gotNew, err := os.ReadFile(written)
	if err != nil {
		t.Fatal(err)
	}
	if string(gotNew) != "new" {
		t.Fatalf("alternate target has wrong bytes: %q", gotNew)
	}
}

func TestIsReadOnlyDestinationError(t *testing.T) {
	if !isReadOnlyDestinationError(errors.New("open /music/file.part: read-only file system")) {
		t.Fatal("expected read-only filesystem error to be detected")
	}
	if isReadOnlyDestinationError(errors.New("network timeout")) {
		t.Fatal("unexpected read-only classification")
	}
}

func TestSaveRequiresMatchingBytesBeforeReuse(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "track.mp3")
	if err := os.WriteFile(target, []byte("existing"), 0o644); err != nil {
		t.Fatal(err)
	}
	wantErr := errors.New("stream interrupted")
	if _, existing, err := Save(iotest.ErrReader(wantErr), target); existing || !errors.Is(err, wantErr) {
		t.Fatalf("reused target without reading body: existing=%v err=%v", existing, err)
	}
	path, existing, err := Save(strings.NewReader("existing"), target)
	if err != nil || !existing || path != target {
		t.Fatalf("did not reuse target: %q %v %v", path, existing, err)
	}
	// A second recording with the same size and name needs its own file.
	other := filepath.Join(dir, "track-1.mp3")
	for attempt := 0; attempt < 2; attempt++ {
		path, existing, err = Save(strings.NewReader("new song"), target)
		if err != nil || existing != (attempt == 1) || path != other {
			t.Fatalf("save %d: %q existing=%v err=%v", attempt, path, existing, err)
		}
	}
	for path, want := range map[string]string{target: "existing", other: "new song"} {
		if b, err := os.ReadFile(path); err != nil || string(b) != want {
			t.Fatalf("%s = %q, %v; want %q", path, b, err, want)
		}
	}
}

func TestSavePreservesEmptyTargets(t *testing.T) {
	target := filepath.Join(t.TempDir(), "track.mp3")
	if err := os.WriteFile(target, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	path, existing, err := Save(strings.NewReader("new"), target)
	if err != nil || existing || path == target {
		t.Fatalf("did not preserve empty target: %q %v %v", path, existing, err)
	}
	old, err := os.ReadFile(target)
	if err != nil || len(old) != 0 {
		t.Fatalf("empty target replaced: %q %v", old, err)
	}
	saved, err := os.ReadFile(path)
	if err != nil || string(saved) != "new" {
		t.Fatalf("bad saved bytes: %q %v", saved, err)
	}
}

func TestSaveCleansPartialDownloadOnReadError(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "track.mp3")
	want := errors.New("stream interrupted")
	_, _, err := Save(io.MultiReader(strings.NewReader("partial"), iotest.ErrReader(want)), target)
	if !errors.Is(err, want) {
		t.Fatalf("lost stream error: %v", err)
	}
	files, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 0 {
		t.Fatalf("failed download left files behind: %v", files)
	}
}

func TestSaveRejectsOversizedBodyWithoutLeavingFiles(t *testing.T) {
	prev := MaxFileBytes
	MaxFileBytes = 8
	defer func() { MaxFileBytes = prev }()

	dir := t.TempDir()
	target := filepath.Join(dir, "huge.mp3")
	if _, _, err := Save(strings.NewReader("0123456789"), target); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("Save err = %v, want ErrTooLarge", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("oversized download left files behind: %v", entries)
	}

	if _, _, err := Save(strings.NewReader("01234567"), target); err != nil {
		t.Fatalf("Save at limit: %v", err)
	}
}

func TestSaveNewNeverReusesExistingFile(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "song.flac")
	if err := os.WriteFile(target, []byte("other release"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := SaveNew(strings.NewReader("this release"), target)
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(dir, "song-1.flac"); got != want {
		t.Fatalf("saved to %q, want %q", got, want)
	}
	for path, want := range map[string]string{target: "other release", got: "this release"} {
		if b, err := os.ReadFile(path); err != nil || string(b) != want {
			t.Fatalf("%s = %q, %v; want %q", path, b, err, want)
		}
	}
}

func TestSkipFinal(t *testing.T) {
	// Ingest reads .flac, say, but not .txt.
	supported := func(name string) bool { return filepath.Ext(name) == ".flac" }
	for reason, want := range map[string]bool{
		SkippedHost:                              true,
		UnsupportedExtension("notes.txt").Reason: true,
		// Ingest has learned the format since.
		UnsupportedExtension("song.flac").Reason: false,
		// A page served without a file name, say: the next response may have one.
		UnsupportedExtension("README").Reason: false,
		// Our policy, which can be relaxed.
		"download URL host is not allowed": false,
		// Our disk, not the link.
		destinationError(os.ErrPermission).Error(): false,
		// Recorded before the reason named the extension, possibly for a name
		// cut short.
		"unsupported file extension":      false,
		`unsupported file extension "`:    false,
		`unsupported file extension ".x`:  false,
		`unsupported file extension ""`:   false,
		`unsupported file extension .txt`: false,
	} {
		if got := SkipFinal(reason, supported); got != want {
			t.Errorf("SkipFinal(%q) = %v, want %v", reason, got, want)
		}
	}
	if got := UnsupportedExtension("notes.txt").Reason; got != `unsupported file extension ".txt"` {
		t.Errorf("reason = %q", got)
	}
}

func TestSaveNeverReusesAPage(t *testing.T) {
	dir := t.TempDir()
	page := filepath.Join(dir, "Song.mp3")
	html := "\n  <!DOCTYPE html><html><title>pixeldrain</title>"
	if err := os.WriteFile(page, []byte(html), 0o600); err != nil {
		t.Fatal(err)
	}
	got, existing, err := Save(strings.NewReader("ID3 audio"), page)
	if err != nil || existing || got != filepath.Join(dir, "Song-1.mp3") {
		t.Fatalf("over a page: %q existing=%v %v", got, existing, err)
	}
	for path, want := range map[string]string{page: html, got: "ID3 audio"} {
		if b, err := os.ReadFile(path); err != nil || string(b) != want {
			t.Errorf("%s holds %q, %v, want %q", path, b, err, want)
		}
	}
	// The audio saved beside it is reused as usual, also when the download
	// asks for the page's name again.
	for _, target := range []string{got, page} {
		if again, existing, err := Save(strings.NewReader("ID3 audio"), target); err != nil || !existing || again != got {
			t.Fatalf("saving %s again: %q existing=%v %v", target, again, existing, err)
		}
	}
}

// pageOnRead writes a page at path when first read, as if another download
// put it there while this one was in flight.
type pageOnRead struct {
	path string
	body io.Reader
	done bool
}

func (r *pageOnRead) Read(p []byte) (int, error) {
	if !r.done {
		r.done = true
		if err := os.WriteFile(r.path, []byte("<html><body>busy</body></html>"), 0o600); err != nil {
			return 0, err
		}
	}
	return r.body.Read(p)
}

func TestSaveDoesNotReuseAPageThatAppearsMidDownload(t *testing.T) {
	target := filepath.Join(t.TempDir(), "Song.mp3")
	got, existing, err := Save(&pageOnRead{path: target, body: strings.NewReader("ID3 audio")}, target)
	if err != nil || existing || filepath.Base(got) != "Song-1.mp3" {
		t.Fatalf("got %q existing=%v %v", got, existing, err)
	}
}

func TestSavePreservesAFileItCannotVerify(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads any file")
	}
	target := filepath.Join(t.TempDir(), "Song.mp3")
	if err := os.WriteFile(target, []byte("ID3 audio"), 0o000); err != nil {
		t.Fatal(err)
	}
	if got, existing, err := Save(strings.NewReader("ID3 audio"), target); err != nil || existing || filepath.Base(got) != "Song-1.mp3" {
		t.Fatalf("got %q existing=%v %v", got, existing, err)
	}
}

func TestSaveStepsPastSymlinks(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "Song.mp3")
	if err := os.Symlink(filepath.Join(dir, "missing"), target); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	other := filepath.Join(dir, "other.mp3")
	if err := os.WriteFile(other, []byte("audio"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, filepath.Join(dir, "Song-1.mp3")); err != nil {
		t.Fatal(err)
	}
	got, existing, err := Save(strings.NewReader("audio"), target)
	if err != nil || existing || filepath.Base(got) != "Song-2.mp3" {
		t.Fatalf("got %q existing=%v %v", got, existing, err)
	}
}

func TestSaveBesideAPageReusesOnlyTheSameBytes(t *testing.T) {
	const page, audio = "<!doctype html><title>pixeldrain</title>", "ID3 audio"
	for _, tc := range []struct {
		name     string
		beside   map[string]string // "-N" name → content; "" is an empty file
		want     string
		existing bool
	}{
		// Pages, empty files and other songs are passed over, up to the
		// first free name.
		{"copy past others", map[string]string{"Song-1.mp3": page, "Song-2.mp3": "", "Song-3.mp3": "other song", "Song-4.mp3": audio}, "Song-4.mp3", true},
		{"none the same", map[string]string{"Song-1.mp3": page, "Song-2.mp3": "", "Song-3.mp3": "other song"}, "Song-4.mp3", false},
		{"copy past a gap", map[string]string{"Song-2.mp3": audio}, "Song-1.mp3", false},
		// A song that only has a copy's name isn't taken for one.
		{"lookalike", map[string]string{"Song-1.mp3": "leak with its own -1 name"}, "Song-2.mp3", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			files := map[string]string{"Song.mp3": page}
			for name, content := range tc.beside {
				files[name] = content
			}
			for name, content := range files {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			got, existing, err := Save(strings.NewReader(audio), filepath.Join(dir, "Song.mp3"))
			if err != nil || existing != tc.existing || got != filepath.Join(dir, tc.want) {
				t.Fatalf("got %q existing=%v %v, want %s existing=%v", got, existing, err, tc.want, tc.existing)
			}
			for name, content := range files {
				if b, _ := os.ReadFile(filepath.Join(dir, name)); string(b) != content {
					t.Errorf("%s now holds %q", name, b)
				}
			}
			if b, _ := os.ReadFile(got); string(b) != audio {
				t.Errorf("%s holds %q", got, b)
			}
		})
	}
}

// copyOnRead writes content at path when first read, as if another download
// of the same file finished while this one was in flight.
type copyOnRead struct {
	path, content string
	body          io.Reader
	done          bool
}

func (r *copyOnRead) Read(p []byte) (int, error) {
	if !r.done {
		r.done = true
		if err := os.WriteFile(r.path, []byte(r.content), 0o600); err != nil {
			return 0, err
		}
	}
	return r.body.Read(p)
}

func TestSaveReusesACopyBesideAPageThatAppearsMidDownload(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "Song.mp3")
	if err := os.WriteFile(target, []byte("<!doctype html>"), 0o600); err != nil {
		t.Fatal(err)
	}
	dup := filepath.Join(dir, "Song-1.mp3")
	got, existing, err := Save(&copyOnRead{path: dup, content: "ID3 audio", body: strings.NewReader("ID3 audio")}, target)
	if err != nil || !existing || got != dup {
		t.Fatalf("got %q existing=%v %v", got, existing, err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 2 {
		t.Fatalf("left %d files, want the page and its copy", len(entries))
	}
}

func TestSaveBesideAPageKeepsOffAnotherSongThatAppearsMidDownload(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "Song.mp3")
	if err := os.WriteFile(target, []byte("<!doctype html>"), 0o600); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(dir, "Song-1.mp3")
	got, existing, err := Save(&copyOnRead{path: other, content: "another song", body: strings.NewReader("ID3 audio")}, target)
	if err != nil || existing || got != filepath.Join(dir, "Song-2.mp3") {
		t.Fatalf("got %q existing=%v %v", got, existing, err)
	}
	if b, _ := os.ReadFile(other); string(b) != "another song" {
		t.Fatalf("the other song now holds %q", b)
	}
}

func TestSaveBesideAPageComparesWholeFiles(t *testing.T) {
	audio := bytes.Repeat([]byte("0123456789abcdef"), 12500) // 200,000 bytes, past one 64 KiB chunk
	late := bytes.Clone(audio)
	late[150000] ^= 1
	for _, tc := range []struct {
		name     string
		beside   []byte
		want     string
		existing bool
	}{
		{"the same", audio, "Song-1.mp3", true},
		{"differs past the first chunk", late, "Song-2.mp3", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "Song.mp3"), []byte("<!doctype html>"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "Song-1.mp3"), tc.beside, 0o600); err != nil {
				t.Fatal(err)
			}
			got, existing, err := Save(bytes.NewReader(audio), filepath.Join(dir, "Song.mp3"))
			if err != nil || existing != tc.existing || got != filepath.Join(dir, tc.want) {
				t.Fatalf("got %q existing=%v %v, want %s existing=%v", got, existing, err, tc.want, tc.existing)
			}
		})
	}
}

// A name taken while a download was in flight sends it to the next free
// name counted from the one asked for, not from the taken name.
func TestSaveStepsFromTheNameAskedFor(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "Song.mp3")
	// Save keeps empty files where they are.
	if err := os.WriteFile(target, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	got, existing, err := Save(&copyOnRead{path: filepath.Join(dir, "Song-1.mp3"), body: strings.NewReader("ID3 audio")}, target)
	if err != nil || existing || got != filepath.Join(dir, "Song-2.mp3") {
		t.Fatalf("Save: got %q existing=%v %v", got, existing, err)
	}
	for _, name := range []string{"Song.mp3", "Song-1.mp3"} {
		if b, err := os.ReadFile(filepath.Join(dir, name)); err != nil || len(b) != 0 {
			t.Errorf("%s holds %q, %v", name, b, err)
		}
	}

	dir = t.TempDir()
	target = filepath.Join(dir, "Song.mp3")
	if err := os.WriteFile(target, []byte("taken"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err = SaveNew(&copyOnRead{path: filepath.Join(dir, "Song-1.mp3"), content: "other", body: strings.NewReader("ID3 audio")}, target)
	if err != nil || got != filepath.Join(dir, "Song-2.mp3") {
		t.Fatalf("SaveNew: got %q %v", got, err)
	}
}

func TestInstallBesideStepsFromName(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"Song.mp3", "Song-1.mp3"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("taken"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	tmp := filepath.Join(dir, ".Song.mp3.part")
	if err := os.WriteFile(tmp, []byte("ID3 audio"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Song-1.mp3 was free when it was picked, and taken by the time of the
	// install.
	got, err := installBeside(tmp, filepath.Join(dir, "Song-1.mp3"), filepath.Join(dir, "Song.mp3"))
	if err != nil || got != filepath.Join(dir, "Song-2.mp3") {
		t.Fatalf("got %q %v", got, err)
	}
}

func TestInstallBesideStepsFromNameWithoutHardLinks(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"Song.mp3", "Song-1.mp3"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("taken"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// A missing source fails os.Link before it looks at the target, so the
	// O_EXCL fallback is the branch that finds Song-1.mp3 taken.
	got, err := installBeside(filepath.Join(dir, "gone.part"), filepath.Join(dir, "Song-1.mp3"), filepath.Join(dir, "Song.mp3"))
	if err == nil || got != filepath.Join(dir, "Song-2.mp3") {
		t.Fatalf("got %q %v", got, err)
	}
	if pathExists(got) {
		t.Fatalf("%s left behind", got)
	}
}

func TestSaveReusesAFileThatAppearsAtTheTargetMidDownload(t *testing.T) {
	target := filepath.Join(t.TempDir(), "Song.mp3")
	got, existing, err := Save(&copyOnRead{path: target, content: "ID3 audio", body: strings.NewReader("ID3 audio")}, target)
	if err != nil || !existing || got != target {
		t.Fatalf("got %q existing=%v %v", got, existing, err)
	}
}

func TestSaveKeepsAnotherSongThatAppearsAtTheTargetMidDownload(t *testing.T) {
	target := filepath.Join(t.TempDir(), "Song.mp3")
	got, existing, err := Save(&copyOnRead{path: target, content: "other", body: strings.NewReader("audio")}, target)
	if err != nil || existing || filepath.Base(got) != "Song-1.mp3" {
		t.Fatalf("got %q existing=%v %v", got, existing, err)
	}
	if b, err := os.ReadFile(target); err != nil || string(b) != "other" {
		t.Fatalf("the other song now holds %q, %v", b, err)
	}
}

func TestSaveSeesAPageBehindAByteOrderMark(t *testing.T) {
	target := filepath.Join(t.TempDir(), "Song.mp3")
	if err := os.WriteFile(target, []byte("\xef\xbb\xbf<!DOCTYPE html><html></html>"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, existing, err := Save(strings.NewReader("ID3 audio"), target); err != nil || existing || filepath.Base(got) != "Song-1.mp3" {
		t.Fatalf("got %q existing=%v %v", got, existing, err)
	}
}

func TestSaveRejectsEmptyBody(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "track.mp3")
	if path, reused, err := Save(strings.NewReader(""), target); err == nil || reused || path != target {
		t.Fatalf("Save returned %q, existing %v, error %v", path, reused, err)
	}
	if _, err := SaveNew(strings.NewReader(""), target); err == nil {
		t.Fatal("SaveNew accepted an empty body")
	}
	if files, err := os.ReadDir(dir); err != nil || len(files) != 0 {
		t.Fatalf("files left behind %v, error %v", files, err)
	}
	if path, reused, err := Save(strings.NewReader("song"), target); err != nil || reused || path != target {
		t.Fatalf("retry returned %q, existing %v, error %v", path, reused, err)
	}
}

func TestSaveRejectsPagesBeforeInstall(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "Song.mp3")
	const page = "\xef\xbb\xbf\n  <!DOCTYPE html><title>try again later</title>"
	if _, err := SaveNew(strings.NewReader(page), target); err == nil {
		t.Fatal("SaveNew accepted a page")
	}
	if path, reused, err := Save(strings.NewReader("ID3 song"), target); err != nil || reused || path != target {
		t.Fatalf("retry returned %q, existing %v, error %v", path, reused, err)
	}
	for range 2 {
		if _, reused, err := Save(strings.NewReader(page), target); err == nil || reused {
			t.Fatalf("page accepted beside existing audio: reused %v, error %v", reused, err)
		}
	}
	if files, err := os.ReadDir(dir); err != nil || len(files) != 1 {
		t.Fatalf("files left behind %v, error %v", files, err)
	}
	if b, err := os.ReadFile(target); err != nil || string(b) != "ID3 song" {
		t.Fatalf("existing audio now holds %q, %v", b, err)
	}
}
