package auth

import (
	"context"
	"net/http"
)

// RequirePlayer demands a player token on every request, whatever Enabled says: the
// internal loopback token is refused, so only a paired device reaches player endpoints.
func (s *Service) RequirePlayer(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tok := bearer(r)
		id, scope, name, ok := s.authenticateToken(tok, clientIP(r, nil))
		if tok == "" || !ok || s.IsInternal(tok) {
			w.Header().Set("WWW-Authenticate", `Bearer realm="tiramisu"`)
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
			return
		}
		if scope != ScopePlayer {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "a player token is required"})
			return
		}
		ctx := context.WithValue(context.WithValue(r.Context(), tokenKey{}, name), playerKey{}, id)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// CreatePlayerToken mints the token a paired player keeps.
func (s *Service) CreatePlayerToken(name string) (id int64, token string, err error) {
	return s.CreateToken(name, ScopePlayer)
}

// playerKey carries the ID of the player token RequirePlayer accepted.
type playerKey struct{}

// PlayerDevice names the paired device behind a request RequirePlayer let through.
func (s *Service) PlayerDevice(r *http.Request) (id int64, name string, ok bool) {
	id, ok = r.Context().Value(playerKey{}).(int64)
	if !ok {
		return 0, "", false
	}
	name, _ = TokenNameFrom(r)
	return id, name, true
}
