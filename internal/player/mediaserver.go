package player

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"tiramisu/internal/catalog/mediaserver"
)

// ErrNoMediaServer means no media server URL and token are configured.
var ErrNoMediaServer = errors.New("no media server configured")

// Issuer derives and revokes per-device media server credentials (*mediaserver.Delegator).
type Issuer interface {
	Issue(ctx context.Context, s mediaserver.Server, d mediaserver.Device) (mediaserver.Credential, error)
	Revoke(ctx context.Context, s mediaserver.Server, d mediaserver.Device) error
}

// jellyfinRecheck bounds how long a cached Jellyfin key is served without checking it still exists.
const jellyfinRecheck = time.Hour

type cachedCred struct {
	server mediaserver.Server
	cred   mediaserver.Credential
	until  time.Time
}

// MediaServers hands each paired device its own credential for the configured media server.
type MediaServers struct {
	config func() mediaserver.Server
	issuer Issuer
	now    func() time.Time
	logf   func(string, ...any)

	mu    sync.Mutex // held across issuing, so one device never gets two Jellyfin keys
	cache map[int64]cachedCred
}

// NewMediaServers reads the configuration through config on every call, so changes apply live.
func NewMediaServers(config func() mediaserver.Server, issuer Issuer, now func() time.Time, logf func(string, ...any)) *MediaServers {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	return &MediaServers{config: config, issuer: issuer, now: now, logf: logf, cache: map[int64]cachedCred{}}
}

func (m *MediaServers) server() (mediaserver.Server, bool) {
	s := m.config()
	if s.Type != "jellyfin" {
		s.Type = "plex"
	}
	return s, s.URL != "" && s.Token != ""
}

// Credential returns dev's credential, from the cache unless refresh is set or it is about to lapse.
func (m *MediaServers) Credential(ctx context.Context, dev mediaserver.Device, refresh bool) (mediaserver.Credential, error) {
	s, ok := m.server()
	if !ok {
		return mediaserver.Credential{}, ErrNoMediaServer
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	if c, ok := m.cache[dev.ID]; ok && !refresh && c.server == s && now.Before(c.until) {
		return c.cred, nil
	}
	cred, err := m.issuer.Issue(ctx, s, dev)
	if err != nil {
		delete(m.cache, dev.ID)
		return mediaserver.Credential{}, err
	}
	until := now.Add(jellyfinRecheck)
	if cred.ExpiresAt > 0 {
		until = time.Unix(cred.ExpiresAt, 0).Add(-time.Hour)
	}
	m.cache[dev.ID] = cachedCred{server: s, cred: cred, until: until}
	return cred, nil
}

// Forget drops dev's cached credential and deletes its Jellyfin key. A Plex transient
// token cannot be revoked: it lapses within 48 h or at the next Plex restart.
func (m *MediaServers) Forget(ctx context.Context, dev mediaserver.Device) {
	m.mu.Lock()
	delete(m.cache, dev.ID)
	m.mu.Unlock()
	s, ok := m.server()
	if !ok {
		return
	}
	if err := m.issuer.Revoke(ctx, s, dev); err != nil {
		m.logf("[Player] media server key of device %d not revoked: %v", dev.ID, err)
	}
}

func (h *handler) mediaServer(w http.ResponseWriter, r *http.Request) {
	if h.d.MediaServer == nil {
		writeError(w, http.StatusNotFound, ErrNoMediaServer.Error())
		return
	}
	var dev mediaserver.Device
	ok := false
	if h.d.Device != nil {
		dev.ID, dev.Name, ok = h.d.Device(r)
	}
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	c, err := h.d.MediaServer.Credential(r.Context(), dev, r.URL.Query().Get("refresh") == "1")
	switch {
	case errors.Is(err, ErrNoMediaServer):
		writeError(w, http.StatusNotFound, err.Error())
	case err != nil:
		writeError(w, http.StatusBadGateway, "media server unreachable: "+err.Error())
	default:
		c.URL = reachableURL(c.URL, r.Host)
		writeJSON(w, http.StatusOK, c)
	}
}

// reachableURL swaps a loopback media server host for the host the device reached Tiramisu
// on: a server on the same machine is configured as localhost, which means nothing to the device.
func reachableURL(raw, reqHost string) string {
	u, err := url.Parse(raw)
	if err != nil || reqHost == "" {
		return raw
	}
	h := u.Hostname()
	if ip := net.ParseIP(h); h != "localhost" && (ip == nil || !ip.IsLoopback()) {
		return raw
	}
	host := reqHost
	if hh, _, err := net.SplitHostPort(reqHost); err == nil {
		host = hh
	}
	host = strings.Trim(host, "[]")
	if ip := net.ParseIP(host); host == "" || host == "localhost" || ip != nil && ip.IsLoopback() {
		return raw
	}
	if u.Port() != "" {
		u.Host = net.JoinHostPort(host, u.Port())
	} else if strings.Contains(host, ":") {
		u.Host = "[" + host + "]"
	} else {
		u.Host = host
	}
	return u.String()
}
