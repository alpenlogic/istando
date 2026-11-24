package main

import (
	"crypto/tls"
	"fmt"
	"net"
	"net/netip"
	"strings"
)

// listenFlag collects -listen addresses; the flag may repeat.
type listenFlag []string

func (l *listenFlag) String() string { return strings.Join(*l, ",") }
func (l *listenFlag) Set(v string) error {
	*l = append(*l, v)
	return nil
}

// listener is one address istando-server serves on.
type listener struct {
	addr string
	tls  bool
}

// planListeners checks each -listen address (SPEC section 11). Every one
// is an explicit IP and port: never a hostname, never all interfaces.
// Loopback may be plain HTTP. Any other address (a sandbox bridge, a
// private overlay network such as Tailscale) is served only over TLS,
// so it needs a certificate. Which devices reach that port is the
// network's own access rules; what they may do is Istando's tokens.
func planListeners(addrs []string, haveCert bool) ([]listener, error) {
	if len(addrs) == 0 {
		addrs = []string{"127.0.0.1:8740"}
	}
	var out []listener
	seen := map[string]bool{}
	for _, a := range addrs {
		ap, err := netip.ParseAddrPort(a)
		if err != nil {
			host, _, splitErr := net.SplitHostPort(a)
			if splitErr == nil && host == "" {
				return nil, fmt.Errorf("-listen %q: name an address; all interfaces is not allowed", a)
			}
			return nil, fmt.Errorf("-listen %q: want IP:port, e.g. 127.0.0.1:8740 (no hostnames)", a)
		}
		ip := ap.Addr()
		switch {
		case ip.IsUnspecified():
			return nil, fmt.Errorf("-listen %q: all interfaces is not allowed", a)
		case ip.IsMulticast() || ap.Port() == 0:
			return nil, fmt.Errorf("-listen %q: not a usable listen address", a)
		case seen[ap.String()]:
			return nil, fmt.Errorf("-listen %q given twice", a)
		}
		seen[ap.String()] = true
		l := listener{addr: ap.String(), tls: !ip.IsLoopback()}
		if l.tls && !haveCert {
			return nil, fmt.Errorf("-listen %q is not loopback, so it is served over TLS only: pass -tls-cert and -tls-key", a)
		}
		out = append(out, l)
	}
	return out, nil
}

// tlsConfig is the server side for non-loopback listeners.
func tlsConfig(certFile, keyFile string) (*tls.Config, error) {
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, fmt.Errorf("TLS certificate: %w", err)
	}
	return &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}, nil
}
