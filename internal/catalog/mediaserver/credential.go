package mediaserver

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// PlexTransientTTL is how long a delegated Plex token is announced as valid: Plex keeps
// it up to 48 h (less if the server restarts), so the client renews an hour early.
const PlexTransientTTL = 47 * time.Hour

// Server is the configured media server and its admin token.
type Server struct {
	Type  string // "plex" or "jellyfin"
	URL   string
	Token string
}

// Device is a paired player, identified by its token's ID.
type Device struct {
	ID   int64
	Name string
}

// Credential is what a player gets to talk to the media server itself; never the admin token.
type Credential struct {
	Type      string `json:"type"`
	URL       string `json:"url"`
	Name      string `json:"name"`
	Token     string `json:"token"`
	ExpiresAt int64  `json:"expires_at"` // Unix seconds, 0 when it does not expire
}

// Delegator derives per-device credentials from the admin token.
type Delegator struct {
	HTTP *http.Client
	Now  func() time.Time
}

// NewDelegator talks to the media server with a short timeout and no retries: a player waits on it.
func NewDelegator() *Delegator {
	return &Delegator{HTTP: &http.Client{Timeout: 10 * time.Second}, Now: time.Now}
}

// Issue returns a credential for dev: a transient token on Plex, the device's own API key on Jellyfin.
func (d *Delegator) Issue(ctx context.Context, s Server, dev Device) (Credential, error) {
	s.URL = strings.TrimRight(s.URL, "/")
	c := Credential{Type: s.Type, URL: s.URL}
	var err error
	switch s.Type {
	case "jellyfin":
		if c.Token, err = d.jellyfinKey(ctx, s, dev); err != nil {
			return Credential{}, err
		}
		c.Name, err = d.jellyfinName(ctx, s)
	default:
		c.Type = "plex"
		if c.Token, err = d.plexTransient(ctx, s); err != nil {
			return Credential{}, err
		}
		c.ExpiresAt = d.Now().Add(PlexTransientTTL).Unix()
		c.Name, err = d.plexName(ctx, s)
	}
	if err != nil {
		return Credential{}, err
	}
	return c, nil
}

// Revoke deletes dev's Jellyfin API keys. Plex has no call to revoke one transient token:
// it lapses within 48 h.
func (d *Delegator) Revoke(ctx context.Context, s Server, dev Device) error {
	if s.Type != "jellyfin" {
		return nil
	}
	s.URL = strings.TrimRight(s.URL, "/")
	keys, err := d.jellyfinKeys(ctx, s)
	if err != nil {
		return err
	}
	for _, k := range keys {
		if ownedBy(k.AppName, dev) {
			if _, err := d.do(ctx, s, http.MethodDelete, "/Auth/Keys/"+url.PathEscape(k.AccessToken), nil); err != nil {
				return err
			}
		}
	}
	return nil
}

// do sends one request with the admin token in a header, never in the URL, so errors cannot leak it.
func (d *Delegator) do(ctx context.Context, s Server, method, path string, q url.Values) ([]byte, error) {
	u := s.URL + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	if s.Type == "jellyfin" {
		req.Header.Set("Authorization", fmt.Sprintf("MediaBrowser Token=%q", s.Token))
	} else {
		req.Header.Set("X-Plex-Token", s.Token)
	}
	resp, err := d.HTTP.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return nil, fmt.Errorf("%s %s: %w", s.Type, path, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w", s.Type, path, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("%s %s: status %d", s.Type, path, resp.StatusCode)
	}
	return body, nil
}

// plexContainer reads the MediaContainer attributes Plex answers in JSON, or in XML when it ignores Accept.
type plexContainer struct {
	Token        string `json:"token" xml:"token,attr"`
	FriendlyName string `json:"friendlyName" xml:"friendlyName,attr"`
}

func parsePlex(body []byte) (plexContainer, error) {
	var j struct {
		MediaContainer plexContainer `json:"MediaContainer"`
	}
	if err := json.Unmarshal(body, &j); err == nil {
		return j.MediaContainer, nil
	}
	var x plexContainer
	if err := xml.Unmarshal(body, &x); err != nil {
		return plexContainer{}, errors.New("plex: unreadable answer")
	}
	return x, nil
}

func (d *Delegator) plexTransient(ctx context.Context, s Server) (string, error) {
	body, err := d.do(ctx, s, http.MethodGet, "/security/token", url.Values{"type": {"delegation"}, "scope": {"all"}})
	if err != nil {
		return "", err
	}
	mc, err := parsePlex(body)
	if err != nil {
		return "", err
	}
	if mc.Token == "" {
		return "", errors.New("plex /security/token: no token in the answer")
	}
	return mc.Token, nil
}

func (d *Delegator) plexName(ctx context.Context, s Server) (string, error) {
	body, err := d.do(ctx, s, http.MethodGet, "/", nil)
	if err != nil {
		return "", err
	}
	mc, err := parsePlex(body)
	return mc.FriendlyName, err
}

type jellyfinKey struct {
	AccessToken string `json:"AccessToken"`
	AppName     string `json:"AppName"`
}

// appName names dev's Jellyfin key; the ID makes it unique, the name makes it readable in the dashboard.
func appName(dev Device) string {
	if dev.Name == "" {
		return "Tiramisu-" + strconv.FormatInt(dev.ID, 10)
	}
	return fmt.Sprintf("Tiramisu-%d %s", dev.ID, dev.Name)
}

func ownedBy(app string, dev Device) bool {
	id := "Tiramisu-" + strconv.FormatInt(dev.ID, 10)
	return app == id || strings.HasPrefix(app, id+" ")
}

func (d *Delegator) jellyfinKeys(ctx context.Context, s Server) ([]jellyfinKey, error) {
	body, err := d.do(ctx, s, http.MethodGet, "/Auth/Keys", nil)
	if err != nil {
		return nil, err
	}
	var r struct {
		Items []jellyfinKey `json:"Items"`
	}
	if err := json.Unmarshal(body, &r); err != nil {
		return nil, errors.New("jellyfin /Auth/Keys: unreadable answer")
	}
	return r.Items, nil
}

func findKey(keys []jellyfinKey, dev Device) string {
	for _, k := range keys {
		if ownedBy(k.AppName, dev) && k.AccessToken != "" {
			return k.AccessToken
		}
	}
	return ""
}

// jellyfinKey reuses dev's key or creates one. Jellyfin 10.10 answers the creation with 204
// and no body, so the new key is read back from the list.
func (d *Delegator) jellyfinKey(ctx context.Context, s Server, dev Device) (string, error) {
	keys, err := d.jellyfinKeys(ctx, s)
	if err != nil {
		return "", err
	}
	if k := findKey(keys, dev); k != "" {
		return k, nil
	}
	body, err := d.do(ctx, s, http.MethodPost, "/Auth/Keys", url.Values{"app": {appName(dev)}})
	if err != nil {
		return "", err
	}
	var created jellyfinKey
	if json.Unmarshal(body, &created) == nil && created.AccessToken != "" {
		return created.AccessToken, nil
	}
	if keys, err = d.jellyfinKeys(ctx, s); err != nil {
		return "", err
	}
	if k := findKey(keys, dev); k != "" {
		return k, nil
	}
	return "", errors.New("jellyfin /Auth/Keys: the new key is not listed")
}

func (d *Delegator) jellyfinName(ctx context.Context, s Server) (string, error) {
	body, err := d.do(ctx, s, http.MethodGet, "/System/Info/Public", nil)
	if err != nil {
		return "", err
	}
	var r struct {
		ServerName string `json:"ServerName"`
	}
	if err := json.Unmarshal(body, &r); err != nil {
		return "", errors.New("jellyfin /System/Info/Public: unreadable answer")
	}
	return r.ServerName, nil
}
