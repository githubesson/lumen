package ingest

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/semaphore"

	"github.com/githubesson/lumen/internal/imagesafe"
	"github.com/githubesson/lumen/internal/library"
	"github.com/githubesson/lumen/internal/musicroots"
	"github.com/githubesson/lumen/internal/pathsafe"
	"github.com/githubesson/lumen/internal/safego"
)

// RescanProgress is updated during a walk; callers can snapshot it for
// progress reporting.
type RescanProgress struct {
	Total     atomic.Int64
	Processed atomic.Int64
	Inserted  atomic.Int64
	Dedup     atomic.Int64
	Unchanged atomic.Int64
	Errored   atomic.Int64
	Pruned    atomic.Int64
	Done      atomic.Bool
	// Failure holds the error that aborted the scan, if any. Without it a scan
	// that died immediately (unreadable music root, say) was indistinguishable
	// from a completed empty one: status reported running:false with all-zero
	// counters and nothing was logged.
	Failure atomic.Pointer[string]
	// Kept lists the folders whose missing files stay in the library because
	// their drive may only be away.
	Kept atomic.Pointer[[]KeptFolder]
}

// FailureMessage returns the recorded abort reason, or "" if the scan did not
// fail.
func (p *RescanProgress) FailureMessage() string {
	if msg := p.Failure.Load(); msg != nil {
		return *msg
	}
	return ""
}

type RescanOptions struct {
	Force bool // re-read even files whose successful-ingest fingerprint matches
	// Gone lists folders whose missing files are gone for good, whatever it
	// looks like: someone who knows said so.
	Gone []string
}

// Rescan walks the configured roots, skipping unchanged successful ingests,
// then reconciles the DB against disk. Force a full read with RescanWithOptions.
func (s *Service) Rescan(ctx context.Context, p *RescanProgress) error {
	return s.RescanWithOptions(ctx, p, RescanOptions{})
}

func (s *Service) RescanWithOptions(ctx context.Context, p *RescanProgress, options RescanOptions) error {
	_, err := safego.Call("library rescan", func() (struct{}, error) {
		return struct{}{}, s.rescan(ctx, p, options)
	})
	// A status reader that observes Done must already see the final error.
	if err != nil {
		msg := err.Error()
		p.Failure.Store(&msg)
	}
	p.Done.Store(true)
	return err
}

var errRootUnavailable = errors.New("music root unavailable")

func (s *Service) rescan(ctx context.Context, p *RescanProgress, options RescanOptions) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	roots := s.AllRoots(ctx)
	s.log().Info("rescan starting", "roots", roots)
	var noted map[string]library.MusicDrive
	if s.Library != nil {
		var err error
		if noted, err = s.Library.MusicDrives(ctx); err != nil {
			return fmt.Errorf("load music drives: %w", err)
		}
	}
	drives := findDrives(roots, noted)
	liveRoots := make([]string, 0, len(roots))
	var unavailable error
	for _, root := range roots {
		info, err := os.Lstat(root)
		if err == nil && !info.IsDir() {
			err = fmt.Errorf("%q is not a directory", root)
		}
		if err != nil {
			s.log().Warn("rescan root unavailable", "root", root, "err", err)
			p.Errored.Add(1)
			unavailable = err
			continue
		}
		liveRoots = append(liveRoots, root)
	}
	var order scanOrder
	if !options.Force && s.Library != nil {
		var err error
		order.fingerprints, err = s.Library.IngestFingerprints(ctx, liveRoots)
		if err != nil {
			return fmt.Errorf("load ingest fingerprints: %w", err)
		}
	}
	var started time.Time // by the database's clock
	begun := time.Now()
	if s.Library != nil {
		deleted, err := s.Library.DeletedTracks(ctx)
		if err != nil {
			return fmt.Errorf("load deleted tracks: %w", err)
		}
		order.wholeFileCopies, err = s.Library.WholeFileAliases(ctx)
		if err != nil {
			return fmt.Errorf("load copies of whole-file recordings: %w", err)
		}
		order.originals = make(map[string]bool)
		for _, paths := range order.wholeFileCopies {
			for _, path := range paths {
				order.originals[path] = false
			}
		}
		started = deleted.LoadedAt
		s.deleted.Store(deleted)
		defer s.deleted.Store(nil)
	}
	scanned := false
	for _, root := range uniqueScanRoots(liveRoots) {
		before := p.Processed.Load()
		beforeInserted := p.Inserted.Load()
		if err := s.rescanRoot(ctx, root, p, &order, drives); err != nil {
			s.log().Warn("rescan root aborted", "root", root, "err", err)
			if errors.Is(err, errRootUnavailable) {
				unavailable = err
				continue
			}
			return err
		}
		scanned = true
		s.log().Info("rescan root done",
			"root", root,
			"processed", p.Processed.Load()-before,
			"inserted", p.Inserted.Load()-beforeInserted,
		)
	}
	if err := s.scanDeferredCopies(ctx, p, &order); err != nil {
		return err
	}
	if scanned && s.Library != nil {
		if err := s.findUploads(ctx, liveRoots, p); err != nil {
			return err
		}
		// Tracks merged before ingest compared duplicates may still show an
		// untagged original's metadata while a tagged copy sits in an alias.
		if n, err := s.Library.AdoptFullerAliases(ctx); err != nil {
			s.log().Warn("adopting fuller aliases failed", "err", err)
		} else if n > 0 {
			s.log().Info("adopted fuller alias metadata", "tracks", n)
		}
		s.settleContested(ctx)
	}
	if s.Library != nil {
		// Even when every drive is away, report kept folders and honor
		// explicit confirmations that their files are gone for good.
		if err := s.pruneMissing(ctx, roots, drives, options.Gone, started, p); err != nil {
			return fmt.Errorf("prune missing: %w", err)
		}
	}
	if !scanned {
		return fmt.Errorf("no usable music roots: %w", unavailable)
	}
	if s.Library != nil {
		drives.noteDown(noted, started.Add(time.Since(begun)))
		if err := s.Library.SaveMusicDrives(ctx, noted); err != nil {
			return fmt.Errorf("save music drives: %w", err)
		}
	}
	s.log().Info("rescan complete",
		"total", p.Total.Load(),
		"processed", p.Processed.Load(),
		"inserted", p.Inserted.Load(),
		"dedup", p.Dedup.Load(),
		"unchanged", p.Unchanged.Load(),
		"errored", p.Errored.Load(),
		"pruned", p.Pruned.Load(),
	)
	return nil
}

const (
	// How far a rescan reads ahead of the file it is writing to the database:
	// at most this many files, with at most this many bytes of pictures whose
	// covers are still being made.
	scanAheadFiles    = 32
	scanAheadPictures = 32 << 20
	// scanCoverMemory bounds what the covers being made at once may allocate.
	// Ordinary covers fit several times; a 6000px one takes it all.
	scanCoverMemory = 256 << 20
)

// Read whole-file copies after their originals, even across different roots.
type scanOrder struct {
	fingerprints    map[string]library.IngestFingerprint
	wholeFileCopies map[string][]string
	originals       map[string]bool // true if walked and skipped as unchanged
	deferred        []string
}

// When FFmpeg returns, a changed copy needs the original's stream hash.
// Revisit a skipped original at most once, and only if the walk saw it.
func (s *Service) scanDeferredCopies(ctx context.Context, p *RescanProgress, order *scanOrder) error {
	for _, path := range order.deferred {
		if err := ctx.Err(); err != nil {
			return err
		}
		for _, original := range order.wholeFileCopies[path] {
			if order.originals[original] {
				p.count(s.IngestFile(ctx, original))
				delete(order.originals, original)
			}
		}
		p.count(s.IngestFile(ctx, path))
	}
	for _, skipped := range order.originals {
		if skipped {
			p.unchanged()
		}
	}
	return ctx.Err()
}

// scanFile is one file on its way through a rescan.
type scanFile struct {
	path  string
	src   *source     // nil when it could not be read ahead
	alias *knownAlias // check both files at the writer instead of reading ahead
	// ready is closed once src's cover is stored.
	ready chan struct{}
}

// rescanRoot reads and writes in walk order except for deferred copies.
// Sequential reads suit spinning disks. Write order determines which copy,
// artist spelling and album cover survive. The reader and writer run side by
// side, and several covers can be processed at once.
func (s *Service) rescanRoot(ctx context.Context, root string, p *RescanProgress, order *scanOrder, drives scanDrives) error {
	s.log().Info("rescan walking", "root", root)
	// Fix non-UTF-8 names before enumerating: renaming a directory during the
	// ingest walk would strand its already-listed children until the next
	// rescan, while a pre-pass keeps everything ingestable in this one.
	s.sanitizeTree(ctx, root)

	readCtx, stop := context.WithCancel(ctx)
	files := make(chan scanFile, scanAheadFiles)
	var walkErr error
	var wg sync.WaitGroup
	defer wg.Wait()
	defer stop()
	wg.Go(func() {
		defer close(files)
		_, walkErr = safego.Call("rescan walk", func() (struct{}, error) {
			return struct{}{}, s.readAhead(readCtx, root, p, order, drives, files, &wg)
		})
	})

	for file := range files {
		select {
		case <-file.ready:
		case <-ctx.Done():
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if file.alias != nil {
			if s.unchangedAlias(ctx, file.path, file.alias, order.fingerprints) {
				p.unchanged()
				continue
			}
			// Cancellation during the lookup isn't a reason to start a read.
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		if len(order.wholeFileCopies[file.path]) != 0 {
			order.deferred = append(order.deferred, file.path)
			continue
		}
		p.count(s.ingestFile(ctx, file.path, nil, false, file.src))
	}
	return walkErr
}

func (p *RescanProgress) unchanged() {
	p.Processed.Add(1)
	p.Dedup.Add(1)
	p.Unchanged.Add(1)
}

// count adds a file that was ingested to the progress.
func (p *RescanProgress) count(out Outcome) {
	p.Processed.Add(1)
	switch {
	case out.Err != nil:
		p.Errored.Add(1)
	case out.Skipped:
		// File vanished between walk and ingest (hard-deleted by the
		// service) — not an error, not a dedup hit.
	case out.Inserted:
		p.Inserted.Add(1)
	default:
		p.Dedup.Add(1)
	}
}

// readAhead walks root and sends the files to ingest, in walk order, with
// their contents read and their covers being stored by goroutines added to wg.
func (s *Service) readAhead(ctx context.Context, root string, p *RescanProgress, order *scanOrder, drives scanDrives, files chan<- scanFile, wg *sync.WaitGroup) error {
	pictures := semaphore.NewWeighted(scanAheadPictures)
	memory := semaphore.NewWeighted(scanCoverMemory)
	// Half the CPUs for reading and making covers, so that a scan leaves room
	// to serve requests.
	cpus := semaphore.NewWeighted(int64(max(1, min(4, runtime.GOMAXPROCS(0)/2))))
	read := func(path string) (*source, error) {
		if err := cpus.Acquire(ctx, 1); err != nil {
			return nil, err
		}
		defer cpus.Release(1)
		stat, err := os.Stat(path)
		if err != nil {
			return nil, nil // ingestFile handles it when its turn comes
		}
		return readSource(ctx, path, stat), nil
	}
	normalize := func(ctx context.Context, data []byte) ([]byte, error) {
		cfg, _, err := imagesafe.DecodeConfig(bytes.NewReader(data))
		if err != nil {
			return nil, err
		}
		// The decoded picture, and the scaler's rows of four float64s.
		need := min(int64(cfg.Height)*int64(cfg.Width*4+maxStoredCoverDimension*32), scanCoverMemory)
		if err := memory.Acquire(ctx, need); err != nil {
			return nil, err
		}
		defer memory.Release(need)
		if err := cpus.Acquire(ctx, 1); err != nil {
			return nil, err
		}
		defer cpus.Release(1)
		return normalizeCoverBytes(ctx, data)
	}

	before := p.Total.Load()
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if cerr := ctx.Err(); cerr != nil {
			return cerr
		}
		if path == root && err == nil && !d.IsDir() {
			err = fmt.Errorf("%q is not a directory", root)
		}
		if err != nil {
			s.log().Warn("rescan walk error", "root", root, "path", path, "err", err)
			drives.failed(path, err)
			p.Errored.Add(1)
			if path == root {
				return fmt.Errorf("%w: %w", errRootUnavailable, err)
			}
			return nil
		}
		if d.IsDir() {
			// Skip personal uploads and any other dotdirs.
			if path != root && strings.HasPrefix(d.Name(), ".") {
				return filepath.SkipDir
			}
			return nil
		}
		if !IsSupported(path) {
			return nil
		}
		p.Total.Add(1)
		abs, absErr := filepath.Abs(path)
		if fingerprint, ok := order.fingerprints[abs]; absErr == nil && ok {
			if matchesFingerprint(d, fingerprint) {
				if _, original := order.originals[path]; original {
					order.originals[path] = true
				} else {
					p.unchanged()
				}
				return nil
			}
		}

		file := scanFile{path: path, ready: make(chan struct{})}
		if order.fingerprints != nil { // never shortcut a forced rescan
			file.alias = s.aliases.get(path)
		}
		if file.alias == nil && len(order.wholeFileCopies[path]) == 0 {
			if file.src, err = read(path); err != nil {
				return err
			}
		}
		if src := file.src; src != nil && src.err == nil && src.md.Picture != nil {
			held := min(int64(len(src.md.Picture)), scanAheadPictures)
			if err := pictures.Acquire(ctx, held); err != nil {
				return err
			}
			wg.Go(func() {
				defer close(file.ready)
				defer pictures.Release(held)
				src.coverPath, src.coverErr = safego.Call("rescan cover", func() (string, error) {
					return s.saveCover(ctx, src, normalize)
				})
				src.md.Picture = nil
			})
		} else {
			close(file.ready)
		}
		select {
		case files <- file:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	s.log().Info("rescan walk finished", "root", root, "supported_files_found", p.Total.Load()-before)
	return err
}

// matchesFingerprint reports whether a walked file is still the one its last
// successful ingest read.
func matchesFingerprint(d fs.DirEntry, fingerprint library.IngestFingerprint) bool {
	info, err := d.Info()
	return err == nil && info.Mode().IsRegular() &&
		info.Size() == fingerprint.Size && info.ModTime().UnixNano() == fingerprint.MTimeNS
}

// Keep separately configured dot-directory roots: an outer scan skips them.
// Reaches also handles symlinks and unreadable ancestors, unlike path prefixes.
func uniqueScanRoots(roots []string) []string {
	out := make([]string, 0, len(roots))
	for i, root := range roots {
		covered := false
		for j, other := range roots {
			if i == j {
				continue
			}
			rootAbs, rootErr := filepath.Abs(root)
			otherAbs, otherErr := filepath.Abs(other)
			if rootErr != nil || otherErr != nil {
				continue
			}
			if rootAbs == otherAbs {
				covered = j < i
			} else {
				covered = musicroots.Reaches(otherAbs, rootAbs, true)
			}
			if covered {
				break
			}
		}
		if !covered {
			out = append(out, root)
		}
	}
	return out
}

// findUploads brings back personal uploads whose file was missing and is there
// again. They aren't walked, as the walk doesn't know whose they are.
func (s *Service) findUploads(ctx context.Context, roots []string, p *RescanProgress) error {
	uploads, err := s.Library.DeletedUploads(ctx)
	if err != nil {
		return fmt.Errorf("load deleted uploads: %w", err)
	}
	for _, u := range uploads {
		if err := ctx.Err(); err != nil {
			return err
		}
		if _, err := os.Stat(u.Path); err == nil && pathsafe.WithinAnyRoot(roots, u.Path) {
			p.Total.Add(1)
			p.count(s.IngestFileAs(ctx, u.Path, &u.OwnerID, false))
		}
	}
	return nil
}

// pruneMissing reconciles tracks + ingest_errors against disk: any row under
// a root whose file no longer exists leaves the library, unless its track has
// another copy to play (PruneByPath), or its drive may only be away, like one
// that isn't mounted. started is when the rescan did.
func (s *Service) pruneMissing(ctx context.Context, roots []string, drives scanDrives, gone []string, started time.Time, p *RescanProgress) error {
	prefixes := make([]string, len(roots))
	for i, root := range roots {
		prefixes[i] = folderPrefix(root)
	}
	paths, err := s.Library.DistinctPathsUnder(ctx, prefixes)
	if err != nil {
		return err
	}
	var missing []string
	absent := map[string]bool{}
	kept := map[string]KeptFolder{} // by missing file
	for _, fp := range paths {
		if err := ctx.Err(); err != nil {
			return err
		}
		d := drives.of(fp)
		var err error
		if d.out == "" {
			if _, err = os.Stat(fp); err == nil {
				continue
			}
			drives.failed(fp, err)
		}
		absent[fp] = true
		// The watcher settles what it just saw go: the new file of a move may
		// still be waiting to be ingested.
		if d.out != "" || errors.Is(err, os.ErrNotExist) && !s.gone.has(fp) {
			missing = append(missing, fp)
		} else if errors.Is(err, fs.ErrPermission) {
			kept[fp] = KeptFolder{Folder: lockedFolder(fp), Reason: KeptUnreadable}
		}
	}
	if len(missing) == 0 {
		return s.reportKept(ctx, prefixes, kept, p)
	}

	files, err := s.Library.LiveFiles(ctx, prefixes)
	if err != nil {
		return err
	}
	live := map[string]bool{}
	for _, f := range files {
		live[f.Path] = true
	}
	left := drives.countSongs(files, absent, started)
	twins, err := s.Library.DeletedTwins(ctx, started)
	if err != nil {
		return err
	}
	neighbor := map[string]string{} // a song still there for each file to prune, as proof of its drive
	var prune, elsewhere, stale []string
	for _, fp := range missing {
		d := drives.of(fp)
		if !live[fp] && !twins[fp] {
			if !d.isOut() {
				stale = append(stale, fp)
			}
			continue
		}
		if !pathsafe.WithinAnyRoot(gone, fp) {
			if d.isOut() {
				kept[fp] = KeptFolder{Folder: d.dir, Reason: d.out}
			} else if _, err := os.Lstat(fp); err == nil { // a link to where nothing is now
				kept[fp] = KeptFolder{Folder: filepath.Dir(fp), Reason: KeptAway}
			} else if folder, song := d.emptied(fp, left); song != "" {
				neighbor[fp] = song
			} else if folder == d.dir {
				kept[fp] = KeptFolder{Folder: folder, Reason: KeptAway}
			} else {
				kept[fp] = KeptFolder{Folder: folder, Reason: KeptEmpty}
			}
		}
		if _, ok := kept[fp]; !ok {
			prune = append(prune, fp)
		} else if !d.unchanged() {
			continue
		}
		// All of a folder's songs may also have been moved to another one.
		elsewhere = append(elsewhere, fp)
		s.gone.add(fp)
		defer s.gone.remove(fp)
	}
	s.playOtherCopies(ctx, elsewhere, nil)
	var pruneErr error
	for _, fp := range prune {
		if err := ctx.Err(); err != nil {
			return err
		}
		// A long rescan checked the first ones a while ago. Their drive comes
		// second: were it to go in between, it would seem to have lost them.
		if _, err := os.Stat(fp); !errors.Is(err, os.ErrNotExist) {
			continue
		}
		if song := neighbor[fp]; song != "" {
			d := drives.of(fp)
			if _, err := os.Stat(song); err != nil || !d.unchanged() {
				kept[fp] = KeptFolder{Folder: d.dir, Reason: KeptAway}
				continue
			}
		}
		removed, err := s.Library.PruneByPath(ctx, fp, started)
		if err != nil {
			s.log().Warn("prune failed", "path", fp, "err", err)
			pruneErr = err
			continue
		}
		if removed {
			p.Pruned.Add(1)
		}
	}
	if n, err := s.Library.ClearStaleIngestErrors(ctx, stale, started); err != nil {
		return fmt.Errorf("clear ingest errors: %w", err)
	} else {
		p.Pruned.Add(n)
	}
	return errors.Join(pruneErr, s.reportKept(ctx, prefixes, kept, p))
}

// reportKept sums up the missing files that are still in the library.
func (s *Service) reportKept(ctx context.Context, prefixes []string, kept map[string]KeptFolder, p *RescanProgress) error {
	if len(kept) == 0 {
		return nil
	}
	files, err := s.Library.LiveFiles(ctx, prefixes)
	if err != nil {
		return err
	}
	tracks := map[KeptFolder]int{}
	for _, f := range files {
		if folder, ok := kept[f.Path]; ok {
			tracks[folder]++
		}
	}
	folders := make([]KeptFolder, 0, len(tracks))
	for folder, n := range tracks {
		s.log().Warn("missing files kept in the library: their drive may be away",
			"folder", folder.Folder, "reason", folder.Reason, "tracks", n)
		folder.Tracks = n
		folders = append(folders, folder)
	}
	slices.SortFunc(folders, func(a, b KeptFolder) int {
		return cmp.Or(cmp.Compare(b.Tracks, a.Tracks), strings.Compare(a.Folder, b.Folder))
	})
	p.Kept.Store(&folders)
	return nil
}
