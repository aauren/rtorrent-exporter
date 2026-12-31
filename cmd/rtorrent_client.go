package cmd

import (
	"errors"
	"net/url"

	"github.com/aauren/rtorrent-exporter/pkg/rtorrentexporter/config"
	"github.com/aauren/rtorrent-exporter/pkg/rtorrentexporter/http"
	"github.com/aauren/rtorrent/rtorrent"
)

const (
	scgiScheme  = "scgi"
	networkTCP  = "tcp"
	networkUnix = "unix"
	// SCGI only sends the path of this along, but the client still needs a URL that it can parse
	scgiRequestURL = "http://scgi/RPC2"
)

// ErrSCGIAddr is what we return for an scgi address that we can't make sense of
var ErrSCGIAddr = errors.New("scgi address must be either scgi://<host>:<port> or scgi:///<path-to-socket>")

// newRtorrentClient sets up a client that talks XML-RPC to rTorrent, over either HTTP or SCGI
func newRtorrentClient(cfg *config.Config) (rtorrent.Client, error) {
	if isSCGIAddr(cfg.Rtorrent.Addr) {
		network, address, err := parseSCGIAddr(cfg.Rtorrent.Addr)
		if err != nil {
			return nil, err
		}
		return rtorrent.NewWithTimeout(scgiRequestURL, rtorrent.NewSCGITransport(network, address), cfg.Rtorrent.Timeout)
	}

	rt := http.NewRoundTripper(http.ClientOpts{
		DialTimeout: cfg.Rtorrent.Timeout,
		Insecure:    cfg.Rtorrent.Insecure,
		Password:    cfg.Rtorrent.Password,
		Username:    cfg.Rtorrent.Username,
	})
	return rtorrent.NewWithTimeout(cfg.Rtorrent.Addr, rt, cfg.Rtorrent.Timeout)
}

func isSCGIAddr(addr string) bool {
	u, err := url.Parse(addr)
	return err == nil && u.Scheme == scgiScheme
}

// parseSCGIAddr returns the network and address to dial, which is a unix socket when the address has a path instead of a host
func parseSCGIAddr(addr string) (string, string, error) {
	u, err := url.Parse(addr)
	if err != nil {
		return "", "", err
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", "", ErrSCGIAddr
	}

	hasPath := u.Path != "" && u.Path != "/"
	switch {
	case u.Host == "" && hasPath:
		return networkUnix, u.Path, nil
	case u.Hostname() != "" && u.Port() != "" && !hasPath:
		return networkTCP, u.Host, nil
	default:
		return "", "", ErrSCGIAddr
	}
}
