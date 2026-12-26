package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/githubesson/lumen/internal/activity"
	"github.com/githubesson/lumen/internal/analysis"
	"github.com/githubesson/lumen/internal/apitracker"
	"github.com/githubesson/lumen/internal/artistgrid"
	"github.com/githubesson/lumen/internal/audiocache"
	"github.com/githubesson/lumen/internal/auth"
	"github.com/githubesson/lumen/internal/config"
	"github.com/githubesson/lumen/internal/db"
	"github.com/githubesson/lumen/internal/filen"
	"github.com/githubesson/lumen/internal/httpapi"
	"github.com/githubesson/lumen/internal/ingest"
	"github.com/githubesson/lumen/internal/invites"
	"github.com/githubesson/lumen/internal/lastfm"
	"github.com/githubesson/lumen/internal/library"
	"github.com/githubesson/lumen/internal/musicroots"
	"github.com/githubesson/lumen/internal/playlists"
	"github.com/githubesson/lumen/internal/preview"
	"github.com/githubesson/lumen/internal/safego"
	"github.com/githubesson/lumen/internal/storage"
	"github.com/githubesson/lumen/internal/tidal"
	"github.com/githubesson/lumen/internal/tidaldl"
	"github.com/githubesson/lumen/internal/users"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	slog.SetDefault(logger)

	cfg, err := config.FromEnv()
	if err != nil {
		logger.Error("config load failed", "err", err)
		os.Exit(1)
	}

	if err := db.Migrate(cfg.DatabaseURL); err != nil {
		logger.Error("migrations failed", "err", err)
		os.Exit(1)
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	// Request-shared work (notably TIDAL singleflight resolution) stays alive
	// until the HTTP drain completes. Background scanners still stop as soon as
	// the signal context above is canceled.
	drainCtx, cancelDrain := context.WithCancel(context.Background())
	defer cancelDrain()
	var workers sync.WaitGroup
	// Every background job goes through here, and every one of them is isolated:
	// chi's Recoverer wraps only the request goroutine, so an unguarded panic in
	// a scan, a rescan or a Last.fm submission would take the whole server down.
	startWorker := func(run func()) {
		workers.Add(1)
		go func() {
			defer workers.Done()
			defer safego.Recover("background job")
			run()
		}()
	}

	pool, err := db.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		logger.Error("db open failed", "err", err)
		os.Exit(1)
	}
	defer pool.Close()

	usersStore := users.NewStore(pool)
	invitesStore := invites.NewStore(pool)
	libraryStore := library.NewStore(pool)
	playlistsStore := playlists.NewStore(pool)
	activityStore := activity.NewStore(pool)
	lastFMStore := lastfm.NewStore(pool)
	musicRootsStore := musicroots.NewStore(pool)
	apiTrackerStore := apitracker.NewStore(pool)
	artistGridStore := artistgrid.NewStore(pool)
	filenStore := filen.NewStore(pool)
	tidalClient := tidal.NewClient(tidal.Config{
		CountryCode: cfg.TIDALCountryCode,
		Quality:     cfg.TIDALQuality,
		HifiAPIURL:  cfg.TIDALHifiAPIURL,
		Background:  drainCtx,
	})
	lastFMClient := lastfm.NewClient(lastfm.Config{
		APIKey:       cfg.LastFMAPIKey,
		SharedSecret: cfg.LastFMSharedSecret,
	})
	lastFMService := &lastfm.Service{
		Client:  lastFMClient,
		Store:   lastFMStore,
		Library: libraryStore,
	}
	sessions := auth.NewSessionStore(pool, cfg.CookieName, cfg.CookieSecure, cfg.SessionTTL)
	startWorker(func() { runRowCleanup(ctx, logger, sessions, activityStore) })

	if err := auth.SeedAdmin(ctx, logger, usersStore, cfg.AdminUsername, cfg.AdminPassword, cfg.AdminPasswordFiles()); err != nil {
		logger.Error("admin seed failed", "err", err)
		os.Exit(1)
	}

	store := storage.NewLocal(cfg.MusicPath)
	ingestSvc := &ingest.Service{
		DB:        pool,
		Library:   libraryStore,
		Storage:   store,
		MusicRoot: cfg.MusicPath,
		Roots: func(ctx context.Context) []string {
			roots := []string{cfg.MusicPath}
			extra, err := musicRootsStore.EnabledPaths(ctx)
			if err != nil {
				if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
					logger.Warn("music roots fetch failed", "err", err)
				}
				return roots
			}
			return append(roots, extra...)
		},
		Logger: logger,
	}
	// Saved TIDAL copies only stand in for `tidal:` refs while playable.
	libraryStore.PlayableRoots = ingestSvc.AllRoots
	// Prime the configured paths so the first playback request needs no root
	// query. Failed loads are logged by the provider and retried on next use.
	ingestSvc.AllRoots(ctx)

	var watcher *ingest.Watcher
	if _, err := os.Stat(cfg.MusicPath); err == nil {
		watcher = ingest.NewWatcher(ingestSvc)
		startWorker(func() { watcher.Run(ctx) })
	} else {
		logger.Warn("music path not found; watcher disabled", "path", cfg.MusicPath)
	}

	refresh := func() {
		// Root writes invalidate the store snapshot. Reload even if filesystem
		// watching is disabled so playback sees admin changes immediately.
		ingestSvc.AllRoots(ctx)
		if watcher != nil {
			watcher.Refresh(ctx)
		}
	}

	if cfg.CoverSignKeyEphemeral {
		logger.Warn("COVER_SIGN_KEY not set; using an ephemeral key — signed cover URLs will rotate on each restart")
	}
	if len(cfg.PublicHosts) == 0 {
		logger.Warn("PUBLIC_HOSTS not set; share links take their host from the request's Host header")
	}

	startWorker(func() { runOrphanCoverSweep(ctx, logger, ingestSvc) })
	startWorker(func() {
		if err := ingestSvc.BackfillBitDepth(ctx); err != nil && ctx.Err() == nil {
			logger.Warn("track bit depth backfill failed", "err", err)
		}
	})
	startWorker(func() {
		if err := ingestSvc.KeepFileTags(ctx); err != nil && ctx.Err() == nil {
			logger.Warn("remembering the tags of files failed", "err", err)
		}
	})

	tidalAudio := audiocache.New(audiocache.Config{
		Dir:          cfg.TIDALCacheDir,
		MaxBytes:     cfg.TIDALCacheMaxBytes,
		MusicRoots:   ingestSvc.AllRoots(ctx),
		MinFreeBytes: cfg.TIDALDownloadMinFreeBytes,
		Secret:       cfg.CoverSignKey,
		Logger:       logger,
	})
	if tidalAudio != nil {
		startWorker(func() { tidalAudio.Run(ctx) })
	}

	previewBuilder := &preview.Builder{CacheDir: cfg.PreviewCacheDir}
	startWorker(func() { runPreviewCachePrune(ctx, logger, previewBuilder) })
	if cfg.APITrackerBaseURL != "" {
		updated, skipped, err := apiTrackerStore.MigrateBaseURL(ctx, cfg.APITrackerBaseURL)
		switch {
		case err != nil:
			// Non-fatal: the scanner's BaseURLOverride below still redirects
			// every scan even when the stored URLs are stale.
			logger.Warn("api tracker base url migration failed", "err", err)
		case updated > 0 || skipped > 0:
			logger.Info("api tracker pins migrated to API_TRACKER_BASE_URL",
				"updated", updated, "skipped", skipped)
		}
	}
	apiTrackerScanner := &apitracker.Scanner{
		Store: apiTrackerStore,
		// Blank API_TRACKER_BASE_URL falls back to apitracker.DefaultBaseURL;
		// when set it also overrides every pin's stored api_base_url.
		Client:          apitracker.NewClient(cfg.APITrackerBaseURL),
		BaseURLOverride: cfg.APITrackerBaseURL,
		Ingest:          ingestSvc,
		Library:         libraryStore,
		Roots:           musicRootsStore,
		Logger:          logger,
		PollInterval:    cfg.APITrackerScanPollInterval,
		FileTimeout:     cfg.APITrackerFileTimeout,
	}
	startWorker(func() { apiTrackerScanner.Run(ctx) })
	artistGridScanner := &artistgrid.Scanner{
		Store:        artistGridStore,
		Client:       artistgrid.NewClient(),
		Ingest:       ingestSvc,
		Library:      libraryStore,
		Roots:        musicRootsStore,
		Logger:       logger,
		PollInterval: cfg.ArtistGridScanPollInterval,
		FileTimeout:  cfg.ArtistGridFileTimeout,
	}
	startWorker(func() { artistGridScanner.Run(ctx) })
	filenScanner := &filen.Scanner{
		Store:        filenStore,
		Ingest:       ingestSvc,
		Library:      libraryStore,
		Roots:        musicRootsStore,
		Logger:       logger,
		PollInterval: cfg.FilenScanPollInterval,
		FileTimeout:  cfg.FilenFileTimeout,
		NodePath:     cfg.FilenDownloaderNode,
		ScriptPath:   cfg.FilenDownloaderScript,
	}
	startWorker(func() { filenScanner.Run(ctx) })
	tidalDownloadStore := tidaldl.NewStore(pool)
	tidalDownloadWorker := &tidaldl.Worker{
		Store:        tidalDownloadStore,
		TIDAL:        tidalClient,
		Ingest:       ingestSvc,
		Library:      libraryStore,
		Roots:        musicRootsStore,
		PrimaryRoot:  cfg.MusicPath,
		Logger:       logger,
		PollInterval: cfg.TIDALDownloadPollInterval,
		FileTimeout:  cfg.TIDALDownloadFileTimeout,
		MinFreeBytes: cfg.TIDALDownloadMinFreeBytes,
	}
	startWorker(func() { tidalDownloadWorker.Run(ctx) })

	analysisWorker := analysis.NewWorker(pool, ingestSvc.AllRoots, cfg.AudioAnalysisConcurrency)
	startWorker(func() { analysisWorker.Run(ctx) })

	handler := httpapi.NewRouter(httpapi.Deps{
		Analysis:         analysisWorker,
		DB:               pool,
		Users:            usersStore,
		Invites:          invitesStore,
		Sessions:         sessions,
		APIKeys:          auth.NewAPIKeyStore(pool),
		Ingest:           ingestSvc,
		Library:          libraryStore,
		Playlists:        playlistsStore,
		Activity:         activityStore,
		TIDAL:            tidalClient,
		TIDALAudio:       tidalAudio,
		LastFM:           lastFMService,
		Storage:          store,
		MusicRoots:       musicRootsStore,
		APITracker:       apiTrackerStore,
		APITrackerScan:   apiTrackerScanner,
		ArtistGrid:       artistGridStore,
		ArtistGridScan:   artistGridScanner,
		Filen:            filenStore,
		FilenScan:        filenScanner,
		TIDALDownloads:   tidalDownloadStore,
		TIDALDownload:    tidalDownloadWorker,
		Preview:          previewBuilder,
		MusicRoot:        cfg.MusicPath,
		Background:       ctx,
		StartJob:         startWorker,
		RefreshScan:      refresh,
		CoverSignKey:     cfg.CoverSignKey,
		TrustedProxies:   cfg.TrustedProxies,
		PublicHosts:      cfg.PublicHosts,
		UploadQuotaBytes: cfg.PersonalUploadQuotaBytes,
	})

	srv := &http.Server{
		Addr:              cfg.HTTPAddr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    64 << 10,
	}

	go func() {
		logger.Info("http listening", "addr", cfg.HTTPAddr)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("http server error", "err", err)
			cancel()
		}
	}()

	<-ctx.Done()
	logger.Info("shutting down")
	shutCtx, shutCancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer shutCancel()
	if err := srv.Shutdown(shutCtx); err != nil {
		logger.Warn("http shutdown incomplete", "err", err)
	}
	cancelDrain()
	if !waitFor(shutCtx, workers.Wait) {
		logger.Warn("background workers did not stop before shutdown deadline")
		return
	}
	if !waitFor(shutCtx, func() {
		apiTrackerScanner.Wait()
		artistGridScanner.Wait()
		filenScanner.Wait()
	}) {
		logger.Warn("background scan jobs did not stop before shutdown deadline")
	}
}

func runRowCleanup(ctx context.Context, logger *slog.Logger, sessions *auth.SessionStore, playback *activity.Store) {
	cleanup := func() {
		deleted, err := sessions.DeleteExpired(ctx)
		if err != nil && !errors.Is(err, context.Canceled) {
			logger.Warn("expired session cleanup failed", "err", err)
		}
		if deleted > 0 {
			logger.Info("expired sessions removed", "count", deleted)
		}
		if err := playback.DeleteStale(ctx); err != nil && !errors.Is(err, context.Canceled) {
			logger.Warn("stale playback activity cleanup failed", "err", err)
		}
	}
	cleanup()
	ticker := time.NewTicker(6 * time.Hour)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			cleanup()
		}
	}
}

// orphanCoverGrace is how old an unreferenced cover must be before the sweep
// removes it. Ingest writes a cover before its transaction commits; the grace
// window keeps a cover alive until that commit references it.
const orphanCoverGrace = time.Hour

func runOrphanCoverSweep(ctx context.Context, logger *slog.Logger, svc *ingest.Service) {
	sweep := func() {
		removed, err := svc.SweepOrphanCovers(ctx, orphanCoverGrace)
		if err != nil {
			if !errors.Is(err, context.Canceled) {
				logger.Warn("orphan cover sweep failed", "err", err)
			}
			return
		}
		if removed > 0 {
			logger.Info("orphan covers removed", "count", removed)
		}
	}
	sweep()
	ticker := time.NewTicker(6 * time.Hour)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			sweep()
		}
	}
}

// previewCacheMaxAge is how long a rendered share preview is kept on disk
// before it is pruned and lazily rebuilt on its next request.
const previewCacheMaxAge = 30 * 24 * time.Hour

func runPreviewCachePrune(ctx context.Context, logger *slog.Logger, builder *preview.Builder) {
	prune := func() {
		removed, err := builder.PruneCache(previewCacheMaxAge)
		if err != nil {
			logger.Warn("preview cache prune failed", "err", err)
			return
		}
		if removed > 0 {
			logger.Info("stale preview renders removed", "count", removed)
		}
	}
	prune()
	ticker := time.NewTicker(6 * time.Hour)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			prune()
		}
	}
}

func waitFor(ctx context.Context, wait func()) bool {
	done := make(chan struct{})
	go func() {
		wait()
		close(done)
	}()
	select {
	case <-done:
		return true
	case <-ctx.Done():
		return false
	}
}
