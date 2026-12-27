package player

import (
	"context"
	"log"
	"net/http"
	"time"

	"tiramisu/internal/catalog/mediaserver"
	"tiramisu/internal/config"
	"tiramisu/internal/library"
	"tiramisu/internal/libraryview"
	"tiramisu/internal/metadb"
	"tiramisu/internal/wanted"
)

// Authority is what the player API takes from the sign-in service (*auth.Service).
type Authority interface {
	TokenMaker
	SignedIn(r *http.Request) bool
	RequirePlayer(next http.Handler) http.Handler
	PlayerDevice(r *http.Request) (id int64, name string, ok bool)
	OnTokenRevoked(f func(metadb.AuthToken))
}

// Wiring names the engine objects NewDeps turns into Deps.
type Wiring struct {
	Auth          Authority
	ClientIP      func(*http.Request) string // honours trusted proxies; nil uses RemoteAddr
	TMDBKey       func() string
	MDBListKey    func() string
	CAFingerprint func() string
	List          func(kind string) ([]library.Item, error) // (*library.Manager).List
	DB            *metadb.DB                                // nil without the state database
	Mount         func() string
	Playback      Playback
	MediaServer   func() (typ, url, token string) // the configured Plex or Jellyfin; nil leaves the source off
	Logf          func(format string, args ...any)
	Title         func(path string) (*libraryview.Detail, bool, error) // (*libraryview.View).Title
	Manager       *library.Manager                                     // with Config, takes the titles the app asks for
	Config        func() *config.Config
	Logger        *log.Logger
}

// NewDeps builds Deps from the running server's objects.
func NewDeps(w Wiring) Deps {
	cd := CatalogDeps{List: w.List, Now: time.Now, Logf: w.Logf}
	d := Deps{Auth: w.Auth, Session: w.Auth.SignedIn, RequirePlayer: w.Auth.RequirePlayer, ClientIP: w.ClientIP,
		TMDBKey: w.TMDBKey, MDBListKey: w.MDBListKey, CAFingerprint: w.CAFingerprint, Mount: w.Mount, Playback: w.Playback, Title: w.Title}
	if w.Manager != nil && w.Config != nil {
		d.Requests = wanted.New(wanted.Deps{Library: w.Manager, Config: w.Config, Logger: w.Logger})
	}
	d.Readers = newReaders(time.Now, nil)
	if w.DB != nil {
		cd.Episodes, cd.Failures = w.DB.AllEpisodes, w.DB.MetadataFailures
		d.Watch = NewWatchStore(w.DB)
		d.Readers.tokens = w.DB.ListAuthTokens
	}
	d.Library = NewCatalog(cd)
	d.Device = w.Auth.PlayerDevice
	if w.MediaServer != nil {
		cfg := func() mediaserver.Server {
			typ, url, tok := w.MediaServer()
			return mediaserver.Server{Type: typ, URL: url, Token: tok}
		}
		ms := NewMediaServers(cfg, mediaserver.NewDelegator(), time.Now, w.Logf)
		d.MediaServer = ms
		w.Auth.OnTokenRevoked(func(t metadb.AuthToken) {
			if t.Scope == "player" {
				go func() {
					ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
					defer cancel()
					ms.Forget(ctx, mediaserver.Device{ID: t.ID, Name: t.Name})
				}()
			}
		})
	}
	return d
}
