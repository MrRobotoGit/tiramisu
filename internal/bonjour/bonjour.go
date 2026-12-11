// Package bonjour announces the player API on the LAN over mDNS/DNS-SD as _tiramisu._tcp.
package bonjour

import (
	"errors"
	"net"
	"os"
	"slices"
	"strings"

	"github.com/grandcat/zeroconf"
)

const service = "_tiramisu._tcp"

// Start announces the service on the LAN interfaces until stop is called. The host name is
// our own (tiramisu-<host>.local): <host>.local belongs to avahi, and a second owner renames the host.
func Start(name string, port int, tls bool) (stop func(), err error) {
	all, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	ifs := make([]nic, 0, len(all))
	for _, it := range all {
		addrs, _ := it.Addrs()
		ifs = append(ifs, nic{it, addrs})
	}
	keep, ips := lan(ifs)
	if len(ips) == 0 {
		return nil, errors.New("no LAN interface with an IPv4 address")
	}
	host, _ := os.Hostname()
	srv, err := zeroconf.RegisterProxy(name, service, "local.", port, hostLabel(host), ips, txt(tls), keep)
	if err != nil {
		return nil, err
	}
	return srv.Shutdown, nil
}

type nic struct {
	net.Interface
	addrs []net.Addr
}

var virtualIface = []string{"docker", "br-", "veth", "virbr", "cni", "flannel"}

// lan keeps the up, multicast, non-loopback, non-virtual interfaces and their IPv4 addresses
// (no link-local): the ones the HTTP listener is reachable on from the LAN.
func lan(ifs []nic) (keep []net.Interface, ips []string) {
	for _, it := range ifs {
		if it.Flags&net.FlagUp == 0 || it.Flags&net.FlagMulticast == 0 ||
			it.Flags&(net.FlagLoopback|net.FlagPointToPoint) != 0 ||
			slices.ContainsFunc(virtualIface, func(p string) bool { return strings.HasPrefix(it.Name, p) }) {
			continue
		}
		var own []string
		for _, a := range it.addrs {
			if n, ok := a.(*net.IPNet); ok {
				if v4 := n.IP.To4(); v4 != nil && !v4.IsLinkLocalUnicast() && !v4.IsLoopback() {
					own = append(own, v4.String())
				}
			}
		}
		if len(own) > 0 {
			keep, ips = append(keep, it.Interface), append(ips, own...)
		}
	}
	return keep, ips
}

// hostLabel is "tiramisu-<first label of host>" as a valid DNS label (a-z, 0-9, '-', at most 63).
func hostLabel(host string) string {
	first, _, _ := strings.Cut(strings.ToLower(host), ".")
	b := []byte(first)
	for i, c := range b {
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') {
			b[i] = '-'
		}
	}
	label := "tiramisu"
	if t := strings.Trim(string(b), "-"); t != "" {
		label += "-" + t
	}
	return strings.TrimRight(label[:min(len(label), 63)], "-")
}

func txt(tls bool) []string {
	if tls {
		return []string{"v=1", "tls=1"}
	}
	return []string{"v=1", "tls=0"}
}

var start = Start // tests replace it

// Announce starts the announcement when enabled. A failure is only logged: the server
// runs without it. The returned stop is always safe to call.
func Announce(enabled bool, name string, port int, tls bool, logf func(string, ...any)) func() {
	if !enabled {
		return func() {}
	}
	stop, err := start(name, port, tls)
	if err != nil {
		logf("[Bonjour] WARNING: not announced: %v", err)
		return func() {}
	}
	logf("[Bonjour] announcing %q as %s on port %d (tls=%t)", name, service, port, tls)
	return stop
}

// InstanceName is "Tiramisu (<host>)", so two servers on one LAN do not share a name.
func InstanceName() string {
	h, err := os.Hostname()
	if h = strings.TrimSuffix(h, ".local"); err != nil || h == "" {
		return "Tiramisu"
	}
	return "Tiramisu (" + h + ")"
}
