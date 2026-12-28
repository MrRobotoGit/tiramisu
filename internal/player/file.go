package player

import (
	"errors"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	handleIdle  = 90 * time.Second
	reapEvery   = 10 * time.Second
	maxSession  = 128
	defaultMIME = "application/octet-stream"
)

var (
	errSwitched = errors.New("session switched title")
	errClosed   = errors.New("player files closed for shutdown")
)

// live holds what every handler has in progress, for Shutdown.
var live struct {
	mu  sync.Mutex
	all []*handles

	requests []Requests
}

// Shutdown cancels the work on the titles asked for, closes every file the player holds open
// and refuses new opens. It runs before exit: those reads go through our own FUSE mount, and
// one still in the kernel when the process exits never gets an answer. The function returned
// waits for the cancelled work to clean up.
func Shutdown() (wait func()) {
	live.mu.Lock()
	all, requests := live.all, live.requests
	live.mu.Unlock()
	for _, r := range requests {
		r.Stop()
	}
	for _, hs := range all {
		hs.close()
	}
	return func() {
		for _, r := range requests {
			r.Wait()
		}
	}
}

type file interface {
	io.ReaderAt
	io.Closer
	Stat() (os.FileInfo, error)
}

type handle struct {
	abs    string
	ready  chan struct{} // closed once the open has finished
	f      file
	mod    time.Time
	err    error
	opened bool
	gone   bool // removed from the session map; closed when unused
	active int
	last   time.Time
}

// handles keeps one open file per player session: each FUSE open activates the torrent.
type handles struct {
	mu   sync.Mutex
	now  func() time.Time
	open func(string) (file, error)
	m    map[string]*handle
	shut bool
}

func newHandles(now func() time.Time) *handles {
	return &handles{now: now, m: map[string]*handle{},
		open: func(p string) (file, error) { return os.Open(p) }}
}

// get returns the session's handle for abs, opening it once; pair every success with release.
func (hs *handles) get(session, abs string) (*handle, file, error) {
	var stale file
	hs.mu.Lock()
	if hs.shut {
		hs.mu.Unlock()
		return nil, nil, errClosed
	}
	hd := hs.m[session]
	if hd != nil && hd.abs != abs {
		stale = hs.dropLocked(session, hd)
		hd = nil
	}
	if hd != nil {
		hd.active++
		hs.mu.Unlock()
		<-hd.ready
		return hs.take(hd)
	}
	hd = &handle{abs: abs, ready: make(chan struct{}), active: 1}
	hs.m[session] = hd
	hs.mu.Unlock()
	if stale != nil {
		stale.Close()
	}

	f, err := hs.open(abs)
	var mod time.Time
	if err == nil {
		if fi, e := f.Stat(); e == nil {
			mod = fi.ModTime()
		}
	}
	hs.mu.Lock()
	hd.f, hd.err, hd.mod, hd.opened = f, err, mod, true
	if err != nil && hs.m[session] == hd {
		delete(hs.m, session)
	}
	if err == nil && hd.gone {
		hd.err = errSwitched
	}
	close(hd.ready)
	hs.mu.Unlock()
	return hs.take(hd)
}

// take returns the opened file, read under the lock: a title switch may unmap and close it.
func (hs *handles) take(hd *handle) (*handle, file, error) {
	hs.mu.Lock()
	f, err := hd.f, hd.err
	if err == nil && f == nil {
		err = errSwitched
	}
	hs.mu.Unlock()
	if err != nil {
		hs.release(hd)
		return nil, nil, err
	}
	return hd, f, nil
}

func (hs *handles) release(hd *handle) {
	hs.mu.Lock()
	hd.active--
	hd.last = hs.now()
	var f file
	if hd.gone && hd.active == 0 && hd.err == errSwitched {
		f, hd.f = hd.f, nil
	}
	hs.mu.Unlock()
	if f != nil {
		f.Close()
	}
}

// dropLocked unmaps hd and returns its file to close now, if the open has finished.
func (hs *handles) dropLocked(session string, hd *handle) file {
	delete(hs.m, session)
	hd.gone = true
	if !hd.opened || hd.f == nil {
		return nil
	}
	f := hd.f
	hd.f = nil
	return f
}

// sweep closes the handles idle for handleIdle.
func (hs *handles) sweep() {
	var idle []file
	hs.mu.Lock()
	now := hs.now()
	for s, hd := range hs.m {
		if hd.opened && hd.active == 0 && now.Sub(hd.last) >= handleIdle {
			if f := hs.dropLocked(s, hd); f != nil {
				idle = append(idle, f)
			}
		}
	}
	hs.mu.Unlock()
	for _, f := range idle {
		f.Close()
	}
}

// close unmaps every session and closes its file; later opens fail.
func (hs *handles) close() {
	var open []file
	hs.mu.Lock()
	hs.shut = true
	for s, hd := range hs.m {
		if f := hs.dropLocked(s, hd); f != nil {
			open = append(open, f)
		}
	}
	hs.mu.Unlock()
	for _, f := range open {
		f.Close()
	}
}

func (hs *handles) reap() {
	for range time.Tick(reapEvery) {
		hs.sweep()
	}
}

func (h *handler) file(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	session := q.Get("session")
	if session == "" || len(session) > maxSession {
		writeError(w, http.StatusBadRequest, "session required")
		return
	}
	var t Title
	ok := false
	if h.d.Library != nil {
		t, ok = h.d.Library.Lookup(q.Get("path"))
	}
	rel := filepath.FromSlash(t.Path)
	if !ok || !filepath.IsLocal(rel) {
		writeError(w, http.StatusNotFound, "unknown title")
		return
	}
	mount := call(h.d.Mount)
	if mount == "" {
		writeError(w, http.StatusServiceUnavailable, "library not mounted")
		return
	}
	hd, f, err := h.files.get(session, filepath.Join(mount, rel))
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "title unavailable")
		return
	}
	defer h.files.release(hd)
	h.noteReader(r, session, t.Path)
	name := path.Base(t.Path)
	w.Header().Set("Content-Type", contentType(name))
	http.ServeContent(w, r, name, hd.mod, io.NewSectionReader(f, 0, t.Size))
}

// contentType is set up front so ServeContent never sniffs (a read at offset 0 per request).
func contentType(name string) string {
	switch strings.ToLower(path.Ext(name)) {
	case ".mkv":
		return "video/x-matroska"
	case ".mp4", ".m4v":
		return "video/mp4"
	case ".mov":
		return "video/quicktime"
	case ".avi":
		return "video/x-msvideo"
	case ".ts", ".m2ts":
		return "video/mp2t"
	case ".webm":
		return "video/webm"
	}
	return defaultMIME
}
