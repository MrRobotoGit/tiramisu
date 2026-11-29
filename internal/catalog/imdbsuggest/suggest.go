// Package imdbsuggest reads the suggestions behind IMDb's search box: unlike TMDB's search they
// forgive typos ("braking bad" is Breaking Bad). Not a documented API, so only a fallback.
package imdbsuggest

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"tiramisu/internal/catalog"
)

// Suggestion is one title IMDb proposes for the typed text.
type Suggestion struct {
	IMDB  string
	Title string
	Kind  string // IMDb's qid: movie, tvMovie, tvSeries, tvMiniSeries, …
	Year  int
}

// Client asks IMDb's suggestion endpoint.
type Client struct {
	baseURL string
	http    *http.Client
}

func NewClient() *Client {
	return &Client{baseURL: "https://v3.sg.media-imdb.com/suggestion", http: catalog.NewClient(8 * time.Second)}
}

// Suggest returns IMDb's titles for text, best first; people and other non-titles are left out.
func (c *Client) Suggest(ctx context.Context, text string) ([]Suggestion, error) {
	text = strings.ToLower(strings.TrimSpace(text))
	if text == "" {
		return nil, nil
	}
	first := "x"
	if r := []rune(text)[0]; r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
		first = string(r)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/"+first+"/"+url.PathEscape(text)+".json", nil)
	if err != nil {
		return nil, err
	}
	resp, err := catalog.Do(ctx, c.http, req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("IMDb suggestions answered %d", resp.StatusCode)
	}
	var body struct {
		D []struct {
			ID  string `json:"id"`
			L   string `json:"l"`
			QID string `json:"qid"`
			Y   int    `json:"y"`
		} `json:"d"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&body); err != nil {
		return nil, err
	}
	out := make([]Suggestion, 0, len(body.D))
	for _, d := range body.D {
		if strings.HasPrefix(d.ID, "tt") && d.QID != "" {
			out = append(out, Suggestion{IMDB: d.ID, Title: d.L, Kind: d.QID, Year: d.Y})
		}
	}
	return out, nil
}
