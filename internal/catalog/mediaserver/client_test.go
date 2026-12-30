package mediaserver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func TestJellyfinUpdatePaths(t *testing.T) {
	var mu sync.Mutex
	var posted []jellyfinUpdates
	var validated []jellyfinPathValidation
	var auth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		auth = r.Header.Get("Authorization")
		mu.Unlock()
		switch r.URL.Path {
		case "/Library/VirtualFolders":
			_ = json.NewEncoder(w).Encode([]jellyfinFolder{
				{Locations: []string{"/media/movies"}},
				{Locations: []string{"/media/tv"}},
			})
		case "/Environment/ValidatePath":
			var body jellyfinPathValidation
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			validated = append(validated, body)
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		case "/Library/Media/Updated":
			var body jellyfinUpdates
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			posted = append(posted, body)
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := &JellyfinClient{http: srv.Client(), URL: srv.URL, Token: "tok"}
	paths := []string{
		"movies/Iron_Man_2_2010_2160p.mkv",
		"tv/Severance/Season 02/S02E01.mkv",
		"movies/Iron_Man_2_2010_2160p.mkv",
	}
	if err := client.UpdatePaths(context.Background(), paths); err != nil {
		t.Fatalf("UpdatePaths: %v", err)
	}
	if err := client.UpdatePaths(context.Background(), []string{"inconnu/A.mkv"}); err == nil {
		t.Fatal("unmapped path should fail so the caller can fall back")
	}

	mu.Lock()
	defer mu.Unlock()
	if auth != `MediaBrowser Token="tok"` {
		t.Fatalf("auth = %q", auth)
	}
	if len(validated) != 2 || validated[0].Path != "/media/movies/Iron_Man_2_2010_2160p.mkv" || !validated[0].IsFile ||
		validated[1].Path != "/media/tv/Severance/Season 02/S02E01.mkv" || !validated[1].IsFile {
		t.Fatalf("validated = %#v", validated)
	}
	if len(posted) != 1 || len(posted[0].Updates) != 2 {
		t.Fatalf("posted = %#v", posted)
	}
	first, second := posted[0].Updates[0], posted[0].Updates[1]
	if first.Path != "/media/movies/Iron_Man_2_2010_2160p.mkv" || first.UpdateType != "Created" {
		t.Fatalf("first update = %#v", first)
	}
	if second.Path != "/media/tv/Severance/Season 02/S02E01.mkv" || second.UpdateType != "Created" {
		t.Fatalf("second update = %#v", second)
	}
	if err := (&JellyfinClient{}).UpdatePaths(context.Background(), paths); err != nil {
		t.Fatalf("disabled client: %v", err)
	}
}

func TestJellyfinUpdatePathsRejectsAmbiguousLibraryLocations(t *testing.T) {
	var mu sync.Mutex
	posted := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/Library/VirtualFolders":
			_ = json.NewEncoder(w).Encode([]jellyfinFolder{
				{Locations: []string{"/nas/Movies"}},
				{Locations: []string{"/tiramisu/movies"}},
			})
		case "/Library/Media/Updated":
			mu.Lock()
			posted++
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := &JellyfinClient{http: srv.Client(), URL: srv.URL, Token: "tok"}
	err := client.UpdatePaths(context.Background(), []string{"movies/A.mkv"})
	if err == nil || !strings.Contains(err.Error(), "ambiguous library locations") {
		t.Fatalf("UpdatePaths error = %v, want ambiguous-library error", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if posted != 0 {
		t.Fatalf("Media/Updated was called %d times on ambiguity", posted)
	}
}

func TestJellyfinUpdatePathsRejectsMissingMappedPath(t *testing.T) {
	var mu sync.Mutex
	posted := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/Library/VirtualFolders":
			_ = json.NewEncoder(w).Encode([]jellyfinFolder{
				{Locations: []string{"/nas/Movies"}},
			})
		case "/Environment/ValidatePath":
			var body jellyfinPathValidation
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body.Path != "/nas/Movies/A.mkv" || !body.IsFile {
				t.Errorf("ValidatePath body = %#v", body)
			}
			w.WriteHeader(http.StatusNotFound)
		case "/Library/Media/Updated":
			mu.Lock()
			posted++
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := &JellyfinClient{http: srv.Client(), URL: srv.URL, Token: "tok"}
	err := client.UpdatePaths(context.Background(), []string{"movies/A.mkv"})
	if err == nil || !strings.Contains(err.Error(), "validate path") {
		t.Fatalf("UpdatePaths error = %v, want mapped-path validation error", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if posted != 0 {
		t.Fatalf("Media/Updated was called %d times after a failed path validation", posted)
	}
}
