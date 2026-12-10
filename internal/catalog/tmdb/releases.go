package tmdb

import (
	"context"
	"fmt"
	"net/url"
)

// MovieReleaseDate is a dated release event. TMDB types 4 and 5 mean digital and physical.
type MovieReleaseDate struct {
	Type int    `json:"type"`
	Date string `json:"release_date"`
}

// MovieReleaseDates returns release events from every country reported by TMDB.
func (c *Client) MovieReleaseDates(ctx context.Context, movieID int) ([]MovieReleaseDate, error) {
	var payload struct {
		ID      int `json:"id"`
		Results []struct {
			Dates []MovieReleaseDate `json:"release_dates"`
		} `json:"results"`
	}
	u := fmt.Sprintf("%s/movie/%d/release_dates?api_key=%s", baseURL, movieID, url.QueryEscape(c.apiKey))
	if err := c.getJSON(ctx, u, 1<<20, &payload); err != nil {
		return nil, err
	}
	if movieID <= 0 || payload.ID != movieID {
		return nil, fmt.Errorf("TMDB release dates did not identify the requested movie")
	}
	var dates []MovieReleaseDate
	for _, country := range payload.Results {
		dates = append(dates, country.Dates...)
	}
	return dates, nil
}
