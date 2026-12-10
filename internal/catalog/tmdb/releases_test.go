package tmdb

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestMovieReleaseDates(t *testing.T) {
	for _, tc := range []struct {
		name, body    string
		status, count int
		wantErr       bool
	}{
		{"countries flattened", `{"id":7,"results":[{"iso_3166_1":"US","release_dates":[{"type":3,"release_date":"2026-01-01T00:00:00.000Z"}]},{"iso_3166_1":"JP","release_dates":[{"type":4,"release_date":"2026-02-01T00:00:00.000Z"},{"type":5,"release_date":"2026-03-01T00:00:00.000Z"}]}]}`, 200, 3, false},
		{"empty results", `{"id":7,"results":[]}`, 200, 0, false},
		{"wrong movie", `{"id":8,"results":[]}`, 200, 0, true},
		{"malformed JSON", `{`, 200, 0, true},
		{"error payload", `{"success":false}`, 200, 0, true},
		{"not found", `{}`, 404, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/movie/7/release_dates" || r.URL.Query().Get("api_key") != "test&key" {
					t.Errorf("unexpected request: %s", r.URL)
				}
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.body)
			}))
			defer server.Close()
			old := SetBaseURLForTest(server.URL)
			defer SetBaseURLForTest(old)
			dates, err := NewClient("test&key").MovieReleaseDates(context.Background(), 7)
			if (err != nil) != tc.wantErr {
				t.Fatalf("error=%v wantErr=%v", err, tc.wantErr)
			}
			if len(dates) != tc.count {
				t.Fatalf("dates=%v", dates)
			}
			if len(dates) == 3 && (dates[1].Type != 4 || dates[1].Date != "2026-02-01T00:00:00.000Z") {
				t.Fatalf("lost release fields: %v", dates)
			}
		})
	}
}
