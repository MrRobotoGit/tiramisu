package player

import (
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"tiramisu/internal/metadb"
	"tiramisu/internal/monitor/clients"
)

// readerTTL drops a session that stopped without a stop event.
const readerTTL = 2 * time.Minute

type reader struct {
	path, name, ip string
	seen           time.Time
}

// Readers tracks which paired device plays which title, for the dashboard's reader list.
// A nil *Readers records nothing.
type Readers struct {
	mu     sync.Mutex
	now    func() time.Time
	tokens func() ([]metadb.AuthToken, error)
	m      map[string]reader // by player session
}

func newReaders(now func() time.Time, tokens func() ([]metadb.AuthToken, error)) *Readers {
	return &Readers{now: now, tokens: tokens, m: map[string]reader{}}
}

// deviceName is the name the device paired with: the token name without its suffix.
func deviceName(token string) string {
	return strings.TrimSpace(strings.TrimSuffix(token, tokenSuffix))
}

func (r *Readers) note(session, path, name, ip string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	if len(r.m) > 64 {
		r.pruneLocked(now)
	}
	r.m[session] = reader{path: path, name: name, ip: ip, seen: now}
}

func (r *Readers) end(session string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	delete(r.m, session)
	r.mu.Unlock()
}

func (r *Readers) pruneLocked(now time.Time) {
	for s, x := range r.m {
		if now.Sub(x.seen) > readerTTL {
			delete(r.m, s)
		}
	}
}

// AppReaders lists the titles the paired apps are playing now.
func (r *Readers) AppReaders() []clients.AppReader {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pruneLocked(r.now())
	out := make([]clients.AppReader, 0, len(r.m))
	for _, x := range r.m {
		out = append(out, clients.AppReader{File: x.path, Name: x.name, Address: x.ip})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].File+out[i].Address < out[j].File+out[j].Address })
	return out
}

// Paired maps the address of each paired device to its name: the last one its token was
// used from, overridden by the address of a session playing now.
func (r *Readers) Paired() map[string]string {
	if r == nil {
		return nil
	}
	out := map[string]string{}
	if r.tokens != nil {
		if toks, err := r.tokens(); err == nil {
			used := map[string]int64{}
			for _, t := range toks {
				if t.Scope != "player" || t.LastIP == "" {
					continue
				}
				if _, seen := out[t.LastIP]; seen && t.LastUsed < used[t.LastIP] {
					continue
				}
				out[t.LastIP], used[t.LastIP] = deviceName(t.Name), t.LastUsed
			}
		}
	}
	for _, x := range r.AppReaders() {
		out[x.Address] = x.Name
	}
	return out
}

// noteReader records the paired device behind r reading path in session.
func (h *handler) noteReader(r *http.Request, session, path string) {
	if h.d.Readers == nil {
		return
	}
	name := ""
	if h.d.Device != nil {
		if _, n, ok := h.d.Device(r); ok {
			name = deviceName(n)
		}
	}
	ip := remoteIP(r)
	if h.d.ClientIP != nil {
		ip = h.d.ClientIP(r)
	}
	h.d.Readers.note(session, path, name, ip)
}
