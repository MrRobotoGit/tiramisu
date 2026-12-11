package auth

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"tiramisu/internal/metadb"
)

func TestScopeRefusalPlayer(t *testing.T) {
	for _, p := range []string{"/api/player/v1/titles", "/api/library/remove"} {
		if m := scopeRefusal("player", p); m != "" {
			t.Fatalf("%s: %s", p, m)
		}
	}
	for _, p := range []string{"/api/library/list", "/api/library/add", "/api/library/removex", "/mcp", "/api/auth/tokens", "/api/config/history", "/api/player/v1x", "/api/player"} {
		if scopeRefusal("player", p) == "" {
			t.Fatalf("player token opened %s", p)
		}
	}
	if scopeRefusal("api", "/api/player/v1/titles") != "" {
		t.Fatal("api token must keep reaching the HTTP API")
	}
}

func playerFixture(t *testing.T, enable bool) (*Service, http.Handler, map[string]string) {
	t.Helper()
	s, _, _ := newTestService(t)
	if enable {
		if _, err := s.Setup("admin", "correct horse", "", ""); err != nil {
			t.Fatal(err)
		}
	}
	_, pl, err := s.CreatePlayerToken("tv")
	if err != nil {
		t.Fatal(err)
	}
	_, api, _ := s.CreateToken("a", ScopeAPI)
	mux := http.NewServeMux()
	mux.Handle("/api/player/v1/titles", s.RequirePlayer(okHandler()))
	toks := map[string]string{"player": pl, "api": api, "internal": s.InternalToken()}
	return s, mux, toks
}

func checkPlayerRoute(t *testing.T, h http.Handler, toks map[string]string) {
	t.Helper()
	bear := func(v string) map[string]string { return map[string]string{"Authorization": "Bearer " + v} }
	const p = "/api/player/v1/titles"
	if w := do(h, "GET", p, nil); w.Code != 401 {
		t.Fatalf("no token: %d", w.Code)
	}
	if w := do(h, "GET", p, bear("tmr_garbage")); w.Code != 401 {
		t.Fatalf("bad token: %d", w.Code)
	}
	if w := do(h, "GET", p, bear(toks["api"])); w.Code != 403 {
		t.Fatalf("api token: %d", w.Code)
	}
	if w := do(h, "GET", p, bear(toks["internal"])); w.Code != 401 {
		t.Fatalf("internal token: %d", w.Code)
	}
	if w := do(h, "GET", p, bear(toks["player"])); w.Code != 200 {
		t.Fatalf("player token: %d", w.Code)
	}
}

func TestRequirePlayerAccessOff(t *testing.T) {
	s, mux, toks := playerFixture(t, false)
	if s.Enabled() {
		t.Fatal("access should be off")
	}
	checkPlayerRoute(t, mux, toks)
}

func TestRequirePlayerAccessOn(t *testing.T) {
	s, mux, toks := playerFixture(t, true)
	if !s.Enabled() {
		t.Fatal("access should be on")
	}
	h := Wrap(s, nil, mux)
	checkPlayerRoute(t, h, toks)
	// A player token opens nothing else but library removal.
	bear := map[string]string{"Authorization": "Bearer " + toks["player"]}
	if w := do(h, "POST", "/api/library/remove", bear); w.Code == 401 || w.Code == 403 {
		t.Fatalf("library remove refused to the player token: %d", w.Code)
	}
	for _, p := range []string{"/api/library/add", "/mcp", "/api/auth/tokens"} {
		if w := do(h, "POST", p, bear); w.Code != 403 {
			t.Fatalf("%s: %d", p, w.Code)
		}
	}
}

func TestRequirePlayerNamesToken(t *testing.T) {
	s, _, _ := newTestService(t)
	_, tok, _ := s.CreatePlayerToken("living room")
	var got string
	h := s.RequirePlayer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { got, _ = TokenNameFrom(r) }))
	do(h, "GET", "/x", map[string]string{"Authorization": "Bearer " + tok})
	if got != "living room" {
		t.Fatalf("name %q", got)
	}
}

func TestCreateTokenAcceptsPlayer(t *testing.T) {
	s, _, _ := newTestService(t)
	if _, _, err := s.CreateToken("tv", "player"); err != nil {
		t.Fatal(err)
	}
	_, _, err := s.CreateToken("x", "bogus")
	if !errors.Is(err, ErrBadScope) || !strings.Contains(err.Error(), `"mcp", "api" or "player"`) {
		t.Fatalf("%v", err)
	}
}

// Player tokens come only from pairing: the token route refuses to mint one.
func TestCreateTokenRouteRefusesPlayer(t *testing.T) {
	s, _, _ := newTestService(t)
	mux := http.NewServeMux()
	Register(mux, s, nil)
	r := httptest.NewRequest("POST", "/api/auth/tokens", strings.NewReader(`{"name":"tv","scope":"player"}`))
	w := httptest.NewRecorder()
	Wrap(s, nil, mux).ServeHTTP(w, r)
	if w.Code != 400 {
		t.Fatalf("player scope through /api/auth/tokens: %d %s", w.Code, w.Body)
	}
	if list, _ := s.Tokens(); len(list) != 0 {
		t.Fatalf("token created: %+v", list)
	}
}

func TestPairPathsExempt(t *testing.T) {
	for _, c := range []struct {
		method, path string
		want         bool
	}{
		{"POST", "/api/player/v1/pair", true},
		{"GET", "/api/player/v1/pair/abc", true},
		{"GET", "/api/player/v1/pair", false},
		{"POST", "/api/player/v1/pair/abc", false},
		{"GET", "/api/player/v1/pair/", false},
		{"GET", "/api/player/v1/pair/x/y", false},
		{"POST", "/api/player/v1/pair/x/y", false},
		{"GET", "/api/player/v1/pairings", false},
		{"POST", "/api/player/v1/pairings/x/approve", false},
		{"POST", "/api/player/v1/pairx", false},
	} {
		if exempt(c.method, c.path) != c.want {
			t.Errorf("exempt(%s %s) = %v", c.method, c.path, !c.want)
		}
	}
}

func TestSignedIn(t *testing.T) {
	s, _, _ := newTestService(t)
	var got bool
	h := Wrap(s, nil, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { got = s.SignedIn(r) }))
	do(h, "GET", "/x", nil)
	if !got {
		t.Fatal("access off: the Control Panel is open, SignedIn must say so")
	}
	sess, err := s.Setup("admin", "correct horse", "", "")
	if err != nil {
		t.Fatal(err)
	}
	_, pl, _ := s.CreatePlayerToken("tv")
	got = false
	do(h, "GET", "/x", map[string]string{"Cookie": cookieName + "=" + sess})
	if !got {
		t.Fatal("signed-in session not recognised")
	}
	got = true
	do(h, "GET", "/api/player/v1/x", map[string]string{"Authorization": "Bearer " + pl, "Cookie": cookieName + "=" + sess})
	if got {
		t.Fatal("a bearer token must never count as a session")
	}
}

func TestRequirePlayerCarriesDevice(t *testing.T) {
	s, _, _ := newTestService(t)
	id, tok, _ := s.CreatePlayerToken("living room")
	var gotID int64
	var gotName string
	var ok bool
	h := s.RequirePlayer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { gotID, gotName, ok = s.PlayerDevice(r) }))
	do(h, "GET", "/x", map[string]string{"Authorization": "Bearer " + tok})
	if !ok || gotID != id || gotName != "living room" {
		t.Fatalf("device %d %q %v, want %d", gotID, gotName, ok, id)
	}
	if _, _, ok := s.PlayerDevice(httptest.NewRequest("GET", "/x", nil)); ok {
		t.Fatal("a request without a player token has no device")
	}
}

func TestRevokeHookSeesTheToken(t *testing.T) {
	s, _, _ := newTestService(t)
	id, _, _ := s.CreatePlayerToken("tv")
	var got []string
	s.OnTokenRevoked(func(t metadb.AuthToken) { got = append(got, fmt.Sprintf("%d %s %s", t.ID, t.Name, t.Scope)) })
	if err := s.RevokeToken(id); err != nil {
		t.Fatal(err)
	}
	if err := s.RevokeToken(id); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second revoke: %v", err)
	}
	if want := fmt.Sprintf("%d tv player", id); len(got) != 1 || got[0] != want {
		t.Fatalf("hook calls %q, want [%q]", got, want)
	}
}
