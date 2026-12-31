package rtorrentexporter

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/aauren/rtorrent-exporter/pkg/rtorrentexporter/tracker"
	"github.com/aauren/rtorrent/rtorrent"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type scrapeKey struct{}

// contextTransport fails the test for any request that wasn't made with the scrape's context
type contextTransport struct {
	t    *testing.T
	base http.RoundTripper
}

func (ct contextTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	assert.Equal(ct.t, "ours", r.Context().Value(scrapeKey{}), "a request lost its context")
	return ct.base.RoundTrip(r)
}

func TestExporter_contextReachesEveryRequest(t *testing.T) {
	t.Parallel()
	// Without view sizes or batching we go through every fallback on the way to the lists
	for name, unsupported := range map[string][]string{"batched": nil, "every fallback": {methodMulticall, methodViewSize}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := &rtorrentFixture{torrents: 1, unsupported: unsupported, replies: map[string]*fixtureReply{}}
			srv := httptest.NewServer(f)
			t.Cleanup(srv.Close)
			c, err := rtorrent.New(srv.URL, contextTransport{t, srv.Client().Transport})
			require.NoError(t, err)
			t.Cleanup(func() { _ = c.Close() })

			tc := tracker.NewCacher(nil, tracker.CacheOpts{MaxParallelRequests: 1, MinAge: time.Minute, MaxAge: time.Hour})
			e := New(c, CollectorOpts{DownloadDetails: true, CollectTrackerInfo: true, TC: tc})
			ctx := context.WithValue(t.Context(), scrapeKey{}, "ours")

			require.NoError(t, e.PreWarmCaches(ctx))
			assert.InDelta(t, 1, gatheredCounts(t, e.WithContext(ctx))["rtorrent_downloads"], 0)
			assert.Equal(t, 2, f.requestsByMethod()["d.multicall2"], "pre-warming and details should both have run")
		})
	}
}

func TestExporter_cancelledContext(t *testing.T) {
	t.Parallel()
	tests := map[string]func(ctx context.Context, e *Exporter) error{
		"scrape": func(ctx context.Context, e *Exporter) error {
			reg := prometheus.NewRegistry()
			if err := reg.Register(e.WithContext(ctx)); err != nil {
				return err
			}
			_, err := reg.Gather()
			return err
		},
		"pre-warming": func(ctx context.Context, e *Exporter) error { return e.PreWarmCaches(ctx) },
	}

	for name, run := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			started := make(chan struct{}, 1)
			srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {
				started <- struct{}{}
				<-t.Context().Done()
			}))
			t.Cleanup(srv.Close)
			c, err := rtorrent.NewWithTimeout(srv.URL, srv.Client().Transport, 0)
			require.NoError(t, err)
			t.Cleanup(func() { _ = c.Close() })

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- run(ctx, New(c, CollectorOpts{CollectTrackerInfo: true})) }()
			<-started
			cancel()

			select {
			case err := <-done:
				require.ErrorContains(t, err, context.Canceled.Error())
			case <-time.After(2 * time.Second):
				t.Fatal("still waiting on rTorrent after the context was cancelled")
			}
		})
	}
}
