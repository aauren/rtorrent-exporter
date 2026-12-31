package http

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testMetricsPath = "/metrics"
	testHelp        = "test"
)

// The handler has to serve whatever registry it was handed, so that RunRoot can fully populate one before a listener exists
func TestNewMetricHandler_servesGivenRegistry(t *testing.T) {
	t.Parallel()
	reg := prometheus.NewRegistry()
	g := prometheus.NewGauge(prometheus.GaugeOpts{Name: "rtorrent_test_value", Help: testHelp})
	g.Set(42)
	reg.MustRegister(g)

	mh := NewMetricHandler(MetricHandlerOpts{
		MetricsAddr:    "127.0.0.1:0",
		MetricsPath:    testMetricsPath,
		MetricsTimeout: time.Second,
		Gatherer:       reg,
	})

	rec := httptest.NewRecorder()
	mh.Server.Handler.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, testMetricsPath, nil))

	require.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), "rtorrent_test_value 42")
}

// blockingCollector stands in for an rTorrent that never answers
type blockingCollector struct {
	ctx     context.Context // Same as the real one, Collect doesn't take a context
	started chan<- struct{}
	stopped chan<- error
}

var blockingDesc = prometheus.NewDesc("rtorrent_test_blocking", testHelp, nil, nil)

func (c blockingCollector) Describe(ch chan<- *prometheus.Desc) { ch <- blockingDesc }

func (c blockingCollector) Collect(chan<- prometheus.Metric) {
	c.started <- struct{}{}
	<-c.ctx.Done()
	c.stopped <- c.ctx.Err()
}

func TestNewMetricHandler_scrapeCollector(t *testing.T) {
	t.Parallel()

	t.Run("is served next to the gatherer on every scrape", func(t *testing.T) {
		t.Parallel()
		reg := prometheus.NewRegistry()
		reg.MustRegister(prometheus.NewGauge(prometheus.GaugeOpts{Name: "rtorrent_test_static", Help: testHelp}))
		mh := NewMetricHandler(MetricHandlerOpts{
			MetricsPath: testMetricsPath,
			Gatherer:    reg,
			ScrapeCollector: func(context.Context) prometheus.Collector {
				return prometheus.NewGauge(prometheus.GaugeOpts{Name: "rtorrent_test_scrape", Help: testHelp})
			},
		})

		for range 2 {
			rec := httptest.NewRecorder()
			mh.Server.Handler.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, testMetricsPath, nil))
			require.Equal(t, http.StatusOK, rec.Code)
			assert.Contains(t, rec.Body.String(), "rtorrent_test_static 0")
			assert.Contains(t, rec.Body.String(), "rtorrent_test_scrape 0")
		}
	})

	t.Run("stops when the scraper hangs up", func(t *testing.T) {
		t.Parallel()
		started, stopped := make(chan struct{}, 1), make(chan error, 1)
		mh := NewMetricHandler(MetricHandlerOpts{
			MetricsPath: testMetricsPath,
			Gatherer:    prometheus.NewRegistry(),
			ScrapeCollector: func(ctx context.Context) prometheus.Collector {
				return blockingCollector{ctx: ctx, started: started, stopped: stopped}
			},
		})
		srv := httptest.NewServer(mh.Server.Handler)
		t.Cleanup(srv.Close)

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+testMetricsPath, nil)
		require.NoError(t, err)
		go func() {
			if resp, err := srv.Client().Do(req); err == nil {
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
			}
		}()
		<-started
		cancel()

		select {
		case err := <-stopped:
			require.ErrorIs(t, err, context.Canceled)
		case <-time.After(2 * time.Second):
			t.Fatal("the scrape kept going after its client hung up")
		}
	})
}
