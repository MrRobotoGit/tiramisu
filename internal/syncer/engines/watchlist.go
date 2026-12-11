package engines

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"tiramisu/internal/config"
	"tiramisu/internal/library"
	"tiramisu/internal/metadb"
	"tiramisu/internal/prowlarr"
)

// WatchlistSyncer runs the watchlist sync in pure Go (Fase 2).
type WatchlistSyncer struct {
	engine *WatchlistGoEngine
}

// WatchlistSyncerConfig holds config for the Go watchlist engine.
type WatchlistSyncerConfig struct {
	MovieReleaseTitleCheck  string
	MovieRequireHomeRelease bool
	MovieFilenameCheck      string

	DB              *metadb.DB
	AudioRegistry   library.AudioRegistry
	Release         ReleaseFunc
	GoStormURL      string
	Torrents        Backend // the engine (stub URLs still use GoStormURL)
	TMDBAPIKey      string
	TorrentioURL    string
	PlexURL         string
	PlexToken       string
	PlexSection     int
	MoviesDir       string
	MediaServerType string
	LogsDir         string
	ProwlarrCfg     prowlarr.ConfigProwlarr
	QualityScoring  config.QualityScoringConfig
	Language        config.LanguageConfig
}

// NewWatchlistSyncer creates a new Go-based watchlist syncer.
func NewWatchlistSyncer(cfg WatchlistSyncerConfig) *WatchlistSyncer {
	exe, _ := os.Executable()
	binDir := filepath.Dir(exe)

	moviesDir := cfg.MoviesDir
	if moviesDir == "" {
		moviesDir = "/mnt/torrserver/movies"
	}
	logsDir := cfg.LogsDir
	if logsDir == "" {
		logsDir = filepath.Join(binDir, "logs")
	}

	engineCfg := WatchlistConfig{
		MovieReleaseTitleCheck:  cfg.MovieReleaseTitleCheck,
		MovieRequireHomeRelease: cfg.MovieRequireHomeRelease,
		MovieFilenameCheck:      cfg.MovieFilenameCheck,

		GoStormURL:      cfg.GoStormURL,
		Torrents:        cfg.Torrents,
		TMDBAPIKey:      cfg.TMDBAPIKey,
		TorrentioURL:    cfg.TorrentioURL,
		PlexURL:         cfg.PlexURL,
		PlexToken:       cfg.PlexToken,
		PlexSection:     cfg.PlexSection,
		MoviesDir:       moviesDir,
		MediaServerType: cfg.MediaServerType,
		LogsDir:         logsDir,
		ProwlarrCfg:     cfg.ProwlarrCfg,
		Weights:         cfg.QualityScoring.MovieWeights(),
		Language:        cfg.Language,
		DB:              cfg.DB,
		AudioRegistry:   cfg.AudioRegistry,
		Release:         cfg.Release,
	}

	return &WatchlistSyncer{
		engine: NewWatchlistGoEngine(engineCfg),
	}
}

func (s *WatchlistSyncer) Name() string { return "watchlist" }

func (s *WatchlistSyncer) Run(ctx context.Context) error {
	if err := s.engine.Run(ctx); err != nil {
		return fmt.Errorf("watchlist sync: %w", err)
	}
	return nil
}
