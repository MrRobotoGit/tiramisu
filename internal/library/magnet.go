package library

import (
	"fmt"
	"net"
	"net/url"
	"regexp"
	"strings"
)

var reMagnetHash = regexp.MustCompile(`(?i)xt=urn:btih:([a-z0-9]{32,40})`)

// BuildMagnet creates a magnet URL from an info hash and optional trackers.
func BuildMagnet(infoHash, name string, trackers []string) string {
	magnet := fmt.Sprintf("magnet:?xt=urn:btih:%s", infoHash)
	if name != "" {
		magnet += fmt.Sprintf("&dn=%s", url.QueryEscape(name))
	}
	for _, tr := range trackers {
		magnet += fmt.Sprintf("&tr=%s", url.QueryEscape(tr))
	}
	return magnet
}

// DefaultTrackers returns the fallback tracker list.
func DefaultTrackers() []string {
	return []string{
		"udp://tracker.opentrackr.org:1337/announce",
		"udp://open.stealth.si:80/announce",
		"udp://tracker.torrent.eu.org:451/announce",
		"udp://exodus.desync.com:6969/announce",
		"udp://tracker.openbittorrent.com:6969/announce",
	}
}

// HashFromMagnet extracts the lowercase info hash from a magnet URI, or "".
func HashFromMagnet(magnet string) string {
	m := reMagnetHash.FindStringSubmatch(magnet)
	if len(m) < 2 {
		return ""
	}
	return strings.ToLower(m[1])
}

// SanitizeMagnet keeps only the info hash, the name and the trackers that are safe to
// announce to. Any other parameter (ws, xs, as, x.pe) makes the engine fetch or dial an
// address the caller picked, from inside the LAN.
func SanitizeMagnet(magnet string) string {
	hash := canonicalHashKey(HashFromMagnet(magnet))
	if hash == "" {
		return magnet
	}
	q := url.Values{}
	if i := strings.IndexByte(magnet, '?'); i >= 0 {
		q, _ = url.ParseQuery(magnet[i+1:])
	}
	var trackers []string
	for _, tr := range q["tr"] {
		if safeTracker(tr) {
			trackers = append(trackers, tr)
		}
	}
	return BuildMagnet(hash, q.Get("dn"), MergeTrackers(trackers))
}

// safeTracker accepts udp/http(s) announce URLs whose host is not loopback, private,
// link-local or unspecified. A name that resolves to such an address is not caught.
func safeTracker(tr string) bool {
	u, err := url.Parse(strings.TrimSpace(tr))
	if err != nil || u.Host == "" {
		return false
	}
	switch strings.ToLower(u.Scheme) {
	case "udp", "http", "https":
	default:
		return false
	}
	host := strings.ToLower(u.Hostname())
	if host == "localhost" || strings.HasSuffix(host, ".localhost") || strings.HasSuffix(host, ".local") {
		return false
	}
	if ip := net.ParseIP(host); ip != nil {
		if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
			ip.IsUnspecified() || ip.IsMulticast() {
			return false
		}
	}
	return true
}
