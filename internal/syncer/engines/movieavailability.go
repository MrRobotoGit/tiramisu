package engines

import (
	"context"
	"log"
	"time"

	"tiramisu/internal/catalog/tmdb"
)

func homeReleaseReached(dates []tmdb.MovieReleaseDate, now time.Time) bool {
	for _, date := range dates {
		if date.Type != 4 && date.Type != 5 {
			continue
		}
		released, err := time.Parse(time.RFC3339, date.Date)
		if err != nil {
			// A date without a time is interpreted as midnight UTC.
			released, err = time.Parse(time.DateOnly, date.Date)
		}
		if err == nil && !released.After(now) {
			return true
		}
	}
	return false
}

// HomeReleaseAllowed is the syncs' gate for a film asked for outside them, whose TMDB id is
// known; required is the MovieRequireHomeRelease setting.
func HomeReleaseAllowed(ctx context.Context, cfg SearchConfig, required bool, tmdbID int, imdbID string) bool {
	return !required || homeReleaseDated(ctx, tmdbID, imdbID, tmdb.NewClient(cfg.TMDBAPIKey), searchLogger(cfg))
}

// An enabled requirement needs positive evidence. Deferrals are not cached as
// failed searches and never establish that an existing release is dead.
func movieHomeReleaseAllowed(ctx context.Context, enabled bool, imdbID string, client *tmdb.Client, logger *log.Logger) bool {
	if !enabled {
		return true
	}
	if ctx.Err() != nil {
		return false
	}
	movies, _, err := client.FindByIMDB(ctx, imdbID)
	if ctx.Err() != nil {
		return false
	}
	if err != nil || len(movies) != 1 || movies[0].ID <= 0 {
		logger.Printf("[MovieAvailability] imdb=%s: movie identity unavailable; deferring", imdbID)
		return false
	}
	return homeReleaseDated(ctx, movies[0].ID, imdbID, client, logger)
}

func homeReleaseDated(ctx context.Context, tmdbID int, imdbID string, client *tmdb.Client, logger *log.Logger) bool {
	dates, err := client.MovieReleaseDates(ctx, tmdbID)
	if ctx.Err() != nil {
		return false
	}
	if err != nil {
		logger.Printf("[MovieAvailability] imdb=%s: release-date lookup failed; deferring", imdbID)
		return false
	}
	if !homeReleaseReached(dates, time.Now()) {
		logger.Printf("[MovieAvailability] imdb=%s: no elapsed digital/physical release date; deferring", imdbID)
		return false
	}
	return true
}
