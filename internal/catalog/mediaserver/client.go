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

type jellyfinPathValidation struct {
	Path   string `json:"Path"`
	IsFile bool   `json:"IsFile,omitempty"` // left out, a file or a folder will do
}

func (c *JellyfinClient) configured() bool { return c.URL != "" && c.Token != "" }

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

func (c *JellyfinClient) validatePath(ctx context.Context, path string, isFile bool) error {
	body, err := json.Marshal(jellyfinPathValidation{Path: path, IsFile: isFile})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(
		ctx, http.MethodPost, c.URL+"/Environment/ValidatePath", bytes.NewReader(body),
	)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	c.authorize(req)
	resp, err := catalog.Do(ctx, c.http, req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("jellyfin validate path %q: status %d", path, resp.StatusCode)
	}
	return nil
}

// UpdatePaths asks Jellyfin to scan only the given relative paths instead of the whole library.
func (c *JellyfinClient) UpdatePaths(ctx context.Context, paths []string) error {
	return c.UpdateChanges(ctx, paths, nil)
}

// UpdateChanges reports created and removed relative paths. Jellyfin answers 204 to any path,
// so each one is checked first: a created stub or a library folder must exist, a removed path
// needs its library folder.
func (c *JellyfinClient) UpdateChanges(ctx context.Context, created, removed []string) error {
	if !c.configured() || len(created)+len(removed) == 0 {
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

	updates := make([]jellyfinUpdate, 0, len(created)+len(removed))
	seen := make(map[string]bool, len(created)+len(removed))
	for _, rel := range created {
		_, mapped, err := jellyfinMediaPath(folders, rel)
		if err != nil {
			return err
		}
		if seen[mapped] {
			continue
		}
		seen[mapped] = true
		if err := c.validatePath(ctx, mapped, strings.EqualFold(path.Ext(mapped), ".mkv")); err != nil {
			return err
		}
		updates = append(updates, jellyfinUpdate{Path: mapped, UpdateType: "Created"})
	}
	checked := map[string]bool{}
	for _, rel := range removed {
		location, mapped, err := jellyfinMediaPath(folders, rel)
		if err != nil {
			return err
		}
		if seen[mapped] {
			continue
		}
		seen[mapped] = true
		if !checked[location] {
			checked[location] = true
			if err := c.validatePath(ctx, location, false); err != nil {
				return err
			}
		}
		updates = append(updates, jellyfinUpdate{Path: mapped, UpdateType: "Deleted"})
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

// jellyfinMediaPath maps a relative path onto the one library folder of that name, and
// returns the folder and the full path as Jellyfin sees them. A bare name is the folder itself.
func jellyfinMediaPath(folders []jellyfinFolder, rel string) (location, full string, err error) {
	rel = strings.TrimPrefix(strings.ReplaceAll(strings.TrimSpace(rel), "\\", "/"), "/")
	head, rest, sub := strings.Cut(rel, "/")
	if head == "" || (sub && rest == "") {
		return "", "", fmt.Errorf("jellyfin: invalid media path %q", rel)
	}
	var matches []string
	seen := map[string]bool{}
	for _, folder := range folders {
		for _, loc := range folder.Locations {
			loc = strings.TrimRight(strings.ReplaceAll(strings.TrimSpace(loc), "\\", "/"), "/")
			if loc != "" && strings.EqualFold(path.Base(loc), head) {
				mapped := path.Join(loc, rest)
				if !seen[mapped] {
					seen[mapped] = true
					matches = append(matches, mapped)
					location = loc
				}
			}
		}
	}
	switch len(matches) {
	case 0:
		return "", "", fmt.Errorf("jellyfin: no library location for %q", rel)
	case 1:
		return location, matches[0], nil
	default:
		return "", "", fmt.Errorf("jellyfin: ambiguous library locations for %q: %s", rel, strings.Join(matches, ", "))
	}
}
