package mediaserver

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"path"
	"strings"
	"time"

	"tiramisu/internal/catalog"
)

// Client refreshes a media server library section. Each implementation decides what it
// needs: Plex addresses one section and does nothing without an ID, Jellyfin refreshes
// everything and ignores the argument, so callers pass whatever they have and let the
// client skip the call when it cannot make it.
type Client interface {
	RefreshLibrary(ctx context.Context, sectionID int) error
}

// New creates the appropriate client based on server type.
func New(serverType, url, token string) Client {
	switch serverType {
	case "jellyfin":
		return &JellyfinClient{
			http:  catalog.NewClient(15 * time.Second),
			URL:   url,
			Token: token,
		}
	default:
		return &PlexClient{
			http:  catalog.NewClient(15 * time.Second),
			URL:   url,
			Token: token,
		}
	}
}

// PlexClient implements Client for Plex Media Server.
type PlexClient struct {
	http  *http.Client
	URL   string
	Token string
}

// RefreshLibrary triggers a Plex library scan. A section ID of 0 means "not configured",
// the documented way to leave the refresh off.
func (c *PlexClient) RefreshLibrary(ctx context.Context, sectionID int) error {
	if c.URL == "" || c.Token == "" || sectionID <= 0 {
		return nil
	}

	urlStr := fmt.Sprintf("%s/library/sections/%d/refresh?X-Plex-Token=%s", c.URL, sectionID, c.Token)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, urlStr, nil)
	if err != nil {
		return err
	}

	resp, err := catalog.Do(ctx, c.http, req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("plex refresh: status %d", resp.StatusCode)
	}

	return nil
}

// JellyfinClient implements Client for Jellyfin Media Server.
type JellyfinClient struct {
	http  *http.Client
	URL   string
	Token string
}

type jellyfinFolder struct {
	Locations []string `json:"Locations"`
}

type jellyfinUpdate struct {
	Path       string `json:"Path"`
	UpdateType string `json:"UpdateType"`
}

type jellyfinUpdates struct {
	Updates []jellyfinUpdate `json:"Updates"`
}

func (c *JellyfinClient) authorize(req *http.Request) {
	// Jellyfin 12.0 stopped parsing X-Emby-Token; the MediaBrowser scheme works on 10.x too.
	req.Header.Set("Authorization", fmt.Sprintf("MediaBrowser Token=%q", c.Token))
}

// RefreshLibrary triggers a Jellyfin library scan. sectionID is ignored: the endpoint
// refreshes every library, which is why a Jellyfin setup leaves the section IDs at 0.
func (c *JellyfinClient) RefreshLibrary(ctx context.Context, _ int) error {
	if c.URL == "" || c.Token == "" {
		return nil
	}

	urlStr := fmt.Sprintf("%s/Library/Refresh", c.URL)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, urlStr, nil)
	if err != nil {
		return err
	}
	c.authorize(req)

	resp, err := catalog.Do(ctx, c.http, req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("jellyfin refresh: status %d", resp.StatusCode)
	}

	return nil
}

// UpdatePaths asks Jellyfin to scan only the given relative paths instead of the whole library.
func (c *JellyfinClient) UpdatePaths(ctx context.Context, paths []string) error {
	if c.URL == "" || c.Token == "" || len(paths) == 0 {
		return nil
	}
	req, err := http.NewRequestWithContext(
		ctx, http.MethodGet, c.URL+"/Library/VirtualFolders", nil,
	)
	if err != nil {
		return err
	}
	c.authorize(req)
	resp, err := catalog.Do(ctx, c.http, req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("jellyfin virtual folders: status %d", resp.StatusCode)
	}
	var folders []jellyfinFolder
	if err := json.NewDecoder(resp.Body).Decode(&folders); err != nil {
		return fmt.Errorf("jellyfin virtual folders: %w", err)
	}

	updates := make([]jellyfinUpdate, 0, len(paths))
	seen := make(map[string]bool, len(paths))
	for _, rel := range paths {
		mapped, ok := jellyfinMediaPath(folders, rel)
		if !ok {
			return fmt.Errorf("jellyfin: no library location for %q", rel)
		}
		if !seen[mapped] {
			seen[mapped] = true
			updates = append(updates, jellyfinUpdate{Path: mapped, UpdateType: "Created"})
		}
	}
	body, err := json.Marshal(jellyfinUpdates{Updates: updates})
	if err != nil {
		return err
	}
	req, err = http.NewRequestWithContext(
		ctx, http.MethodPost, c.URL+"/Library/Media/Updated", bytes.NewReader(body),
	)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	c.authorize(req)
	resp, err = catalog.Do(ctx, c.http, req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("jellyfin media update: status %d", resp.StatusCode)
	}
	return nil
}

func jellyfinMediaPath(folders []jellyfinFolder, rel string) (string, bool) {
	rel = strings.TrimPrefix(strings.ReplaceAll(strings.TrimSpace(rel), "\\", "/"), "/")
	head, rest, ok := strings.Cut(rel, "/")
	if !ok || head == "" || rest == "" {
		return "", false
	}
	for _, folder := range folders {
		for _, location := range folder.Locations {
			location = strings.TrimRight(location, "/")
			if location != "" && strings.EqualFold(path.Base(location), head) {
				return path.Join(location, rest), true
			}
		}
	}
	return "", false
}
