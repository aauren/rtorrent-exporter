package cmd

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const intReply = `<?xml version="1.0"?><methodResponse><params><param><value><i8>1</i8></value></param></params></methodResponse>`

// newStallingServer sends its headers right away and then holds back the body for delay, reporting each request on the returned channel
func newStallingServer(t *testing.T, delay time.Duration) (string, <-chan struct{}) {
	t.Helper()
	started := make(chan struct{}, 10)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		started <- struct{}{}
		select {
		case <-time.After(delay):
		case <-r.Context().Done():
			return
		}
		_, _ = io.WriteString(w, intReply)
	}))
	t.Cleanup(srv.Close)
	return srv.URL, started
}

func TestNewRtorrentClientTimeout(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		timeout time.Duration
		delay   time.Duration
		calls   int
		wantErr bool
	}{
		{name: "complete response", timeout: 5 * time.Second, calls: 1},
		{name: "stalled body", timeout: 100 * time.Millisecond, delay: time.Minute, calls: 1, wantErr: true},
		{name: "queued behind stalled bodies", timeout: 300 * time.Millisecond, delay: time.Minute, calls: 6, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg := validTestConfig()
			cfg.Rtorrent.Addr, _ = newStallingServer(t, tt.delay)
			cfg.Rtorrent.Timeout = tt.timeout
			c, err := newRtorrentClient(cfg)
			require.NoError(t, err)
			t.Cleanup(func() { _ = c.Close() })

			start := time.Now()
			results := make(chan error, tt.calls)
			for range tt.calls {
				go func() {
					_, err := c.DownloadRate(t.Context())
					results <- err
				}()
			}
			for range tt.calls {
				err := <-results
				if tt.wantErr {
					require.ErrorIs(t, err, context.DeadlineExceeded)
					continue
				}
				require.NoError(t, err)
			}
			// Calls that each got their own timeout one after another would take several times as long
			assert.Less(t, time.Since(start), 3*tt.timeout)
		})
	}
}

// serveSCGI answers every request on a listener with an XML-RPC integer, or never does when stall is set
func serveSCGI(t *testing.T, network, address string, stall bool) net.Addr {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), network, address)
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				// The headers are a netstring like "24:CONTENT_LENGTH\x0010\x00...,", and the body comes right after
				r := bufio.NewReader(conn)
				size, err := r.ReadString(':')
				if err != nil {
					return
				}
				n, _ := strconv.Atoi(strings.TrimSuffix(size, ":"))
				headers := make([]byte, n+1)
				if _, err := io.ReadFull(r, headers); err != nil {
					return
				}
				if stall {
					_, _ = io.Copy(io.Discard, r)
					return
				}
				length, _ := strconv.Atoi(strings.Split(string(headers), "\x00")[1])
				if _, err := io.CopyN(io.Discard, r, int64(length)); err != nil {
					return
				}
				_, _ = fmt.Fprintf(conn, "Status: 200 OK\r\nContent-Type: text/xml\r\nContent-Length: %d\r\n\r\n%s", len(intReply), intReply)
			}()
		}
	}()
	return ln.Addr()
}

func TestNewRtorrentClientSCGI(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		network string
		stall   bool
	}{
		{"over tcp", networkTCP, false},
		{"over unix", networkUnix, false},
		{"tcp timeout", networkTCP, true},
		{"unix timeout", networkUnix, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg := validTestConfig()
			if tt.network == networkUnix {
				socket := filepath.Join(t.TempDir(), "rpc.sock")
				serveSCGI(t, tt.network, socket, tt.stall)
				cfg.Rtorrent.Addr = "scgi://" + socket
			} else {
				cfg.Rtorrent.Addr = "scgi://" + serveSCGI(t, tt.network, "127.0.0.1:0", tt.stall).String()
			}
			if tt.stall {
				cfg.Rtorrent.Timeout = 100 * time.Millisecond
			}
			c, err := newRtorrentClient(cfg)
			require.NoError(t, err)
			t.Cleanup(func() { _ = c.Close() })

			rate, err := c.DownloadRate(t.Context())
			if tt.stall {
				require.ErrorIs(t, err, context.DeadlineExceeded)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, 1, rate)
		})
	}
}

func TestParseSCGIAddr(t *testing.T) {
	t.Parallel()
	tests := []struct {
		addr        string
		wantNetwork string
		wantAddress string
	}{
		{"scgi://127.0.0.1:5000", networkTCP, "127.0.0.1:5000"},
		{"scgi://127.0.0.1:5000/", networkTCP, "127.0.0.1:5000"},
		{"SCGI://localhost:5000", networkTCP, "localhost:5000"},
		{"scgi://[::1]:5000", networkTCP, "[::1]:5000"},
		{"scgi:///run/rtorrent/rpc.sock", networkUnix, "/run/rtorrent/rpc.sock"},
		// Only two slashes, which makes the first directory a host
		{addr: "scgi://run/rtorrent/rpc.sock"},
		{addr: "scgi://127.0.0.1"},
		{addr: "scgi://127.0.0.1:"},
		{addr: "scgi://:5000"},
		{addr: "scgi://127.0.0.1:5000/RPC2"},
		{addr: "scgi://user@127.0.0.1:5000"},
		{addr: "scgi:///"},
		{addr: "scgi://"},
		{addr: "scgi:127.0.0.1:5000"},
		{addr: "scgi:///run/rpc.sock?mode=1"},
	}

	for _, tt := range tests {
		t.Run(tt.addr, func(t *testing.T) {
			t.Parallel()
			require.True(t, isSCGIAddr(tt.addr))
			network, address, err := parseSCGIAddr(tt.addr)
			if tt.wantNetwork == "" {
				require.ErrorIs(t, err, ErrSCGIAddr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantNetwork, network)
			assert.Equal(t, tt.wantAddress, address)
		})
	}
}
