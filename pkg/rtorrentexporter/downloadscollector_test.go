package rtorrentexporter

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aauren/rtorrent-exporter/pkg/rtorrentexporter/tracker"
	"github.com/aauren/rtorrent/rtorrent"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	klog "k8s.io/klog/v2"
)

const (
	testHash = "hash1"
	testName = "name1"
)

// MockDownloadsSource is a mock implementation of the DownloadsSource interface.
type MockDownloadsSource struct {
	mock.Mock
}

func (m *MockDownloadsSource) All(context.Context) ([]string, error) {
	args := m.Called()
	return args.Get(0).([]string), args.Error(1)
}

func (m *MockDownloadsSource) Started(context.Context) ([]string, error) {
	args := m.Called()
	return args.Get(0).([]string), args.Error(1)
}

func (m *MockDownloadsSource) Stopped(context.Context) ([]string, error) {
	args := m.Called()
	return args.Get(0).([]string), args.Error(1)
}

func (m *MockDownloadsSource) Complete(context.Context) ([]string, error) {
	args := m.Called()
	return args.Get(0).([]string), args.Error(1)
}

func (m *MockDownloadsSource) Incomplete(context.Context) ([]string, error) {
	args := m.Called()
	return args.Get(0).([]string), args.Error(1)
}

func (m *MockDownloadsSource) Hashing(context.Context) ([]string, error) {
	args := m.Called()
	return args.Get(0).([]string), args.Error(1)
}

func (m *MockDownloadsSource) Seeding(context.Context) ([]string, error) {
	args := m.Called()
	return args.Get(0).([]string), args.Error(1)
}

func (m *MockDownloadsSource) Leeching(context.Context) ([]string, error) {
	args := m.Called()
	return args.Get(0).([]string), args.Error(1)
}

func (m *MockDownloadsSource) Active(context.Context) ([]string, error) {
	args := m.Called()
	return args.Get(0).([]string), args.Error(1)
}

func (m *MockDownloadsSource) BaseFilename(_ context.Context, hash string) (string, error) {
	args := m.Called(hash)
	return args.String(0), args.Error(1)
}

func (m *MockDownloadsSource) DownloadRate(_ context.Context, hash string) (int, error) {
	args := m.Called(hash)
	return args.Get(0).(int), args.Error(1)
}

func (m *MockDownloadsSource) DownloadTotal(_ context.Context, hash string) (int, error) {
	args := m.Called(hash)
	return args.Get(0).(int), args.Error(1)
}

func (m *MockDownloadsSource) UploadRate(_ context.Context, hash string) (int, error) {
	args := m.Called(hash)
	return args.Get(0).(int), args.Error(1)
}

func (m *MockDownloadsSource) UploadTotal(_ context.Context, hash string) (int, error) {
	args := m.Called(hash)
	return args.Get(0).(int), args.Error(1)
}

func (m *MockDownloadsSource) DownloadWithDetails(_ context.Context, cmds []string) ([][]any, error) {
	args := m.Called(cmds)
	return args.Get(0).([][]any), args.Error(1)
}

func TestNewDownloadsCollector(t *testing.T) {
	t.Parallel()
	ds := new(MockDownloadsSource)
	collectorOpts := CollectorOpts{DownloadDetails: true}
	collector := NewDownloadsCollector(ds, collectorOpts)

	assert.NotNil(t, collector)
	assert.Equal(t, collectorOpts.DownloadDetails, collector.collectOpts.DownloadDetails)
}

func TestDownloadsCollector_collectDownloadCounts(t *testing.T) {
	t.Parallel()
	ds := new(MockDownloadsSource)
	ds.On("All").Return([]string{}, nil)
	ds.On("Started").Return([]string{}, nil)
	ds.On("Stopped").Return([]string{}, nil)
	ds.On("Complete").Return([]string{}, nil)
	ds.On("Incomplete").Return([]string{}, nil)
	ds.On("Hashing").Return([]string{}, nil)
	ds.On("Seeding").Return([]string{}, nil)
	ds.On("Leeching").Return([]string{}, nil)
	ds.On("Active").Return([]string{}, nil)

	collector := NewDownloadsCollector(ds, CollectorOpts{})
	ch := make(chan prometheus.Metric)

	go func() {
		defer close(ch)
		desc, err := collector.collectDownloadCounts(t.Context(), ch)
		assert.Nil(t, desc)
		assert.NoError(t, err)
	}()

	for range ch {
		// Consume the channel
	}
}

func TestDownloadsCollector_collectDownloadDetails(t *testing.T) {
	t.Parallel()
	ds := new(MockDownloadsSource)
	cmds := []string{cmdHash, cmdName, cmdDownRate, cmdDownTotal, cmdUpRate, cmdUpTotal, cmdMessage}
	ds.On("DownloadWithDetails", cmds).Return([][]any{
		{testHash, testName, int64(100), int64(200), int64(300), int64(400), nil},
	}, nil)

	collector := NewDownloadsCollector(ds, CollectorOpts{DownloadDetails: true})
	ch := make(chan prometheus.Metric)

	go func() {
		defer close(ch)
		desc, err := collector.collectDownloadDetails(t.Context(), ch)
		assert.Nil(t, desc)
		assert.NoError(t, err)
	}()

	for range ch {
		// Consume the channel
	}
}

// The desc that comes back with an error is what the invalid metric gets reported under, so it should be one that the details path
// actually owns rather than one the counts path already emitted successfully
func TestDownloadsCollector_collectDownloadDetails_error(t *testing.T) {
	t.Parallel()
	ds := new(MockDownloadsSource)
	ds.On("DownloadWithDetails", defaultActiveCommands).Return([][]any{}, assert.AnError)

	collector := NewDownloadsCollector(ds, CollectorOpts{DownloadDetails: true})
	ch := make(chan prometheus.Metric, 1)

	desc, err := collector.collectDownloadDetails(t.Context(), ch)
	require.ErrorIs(t, err, assert.AnError)
	assert.Equal(t, collector.DownloadRateBytes, desc)
}

func TestDownloadsCollector_parseDownloadDetailsMetrics(t *testing.T) {
	t.Parallel()
	collector := NewDownloadsCollector(nil, CollectorOpts{DownloadDetails: true})
	ch := make(chan prometheus.Metric)
	a := []any{testHash, testName, int64(100), int64(200), int64(300), int64(400)}
	cmds := []string{cmdHash, cmdName, cmdDownRate, cmdDownTotal, cmdUpRate, cmdUpTotal}

	go func() {
		defer close(ch)
		hasMessage, err := collector.parseDownloadDetailsMetrics(a, cmds, ch)
		assert.NoError(t, err)
		assert.False(t, hasMessage)
	}()

	for range ch {
		// Consume the channel
	}
}

// A row that doesn't line up with the commands we sent is rtorrent misbehaving, and that should be an error rather than a panic that
// takes down the exporter
func TestDownloadsCollector_parseDownloadDetailsMetrics_malformedRow(t *testing.T) {
	t.Parallel()
	cmds := []string{cmdHash, cmdName, cmdDownRate, cmdDownTotal, cmdUpRate, cmdUpTotal}
	tests := []struct {
		name string
		row  []any
	}{
		{"empty row", []any{}},
		{"hash only", []any{testHash}},
		{"short row", []any{testHash, testName, int64(100)}},
		{"long row", []any{testHash, testName, int64(100), int64(200), int64(300), int64(400), int64(500)}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			collector := NewDownloadsCollector(nil, CollectorOpts{DownloadDetails: true})
			ch := make(chan prometheus.Metric, len(cmds))

			require.NotPanics(t, func() {
				_, err := collector.parseDownloadDetailsMetrics(tt.row, cmds, ch)
				require.Error(t, err)
			})
		})
	}
}

func TestDownloadsCollector_gatherDownloadDetailLabels(t *testing.T) {
	t.Parallel()
	collector := NewDownloadsCollector(nil, CollectorOpts{})
	torSlice := []any{testHash, testName}

	labels, err := collector.gatherDownloadDetailLabels(torSlice)
	require.NoError(t, err)
	assert.Equal(t, []string{testHash, testName}, labels)
}

// A cache miss and a tracker we couldn't parse should land on the same label value, otherwise the same torrent splits into two series
func TestDownloadsCollector_getURLLabel_cacheMiss(t *testing.T) {
	t.Parallel()
	tc := tracker.NewCacher(nil, tracker.CacheOpts{MaxParallelRequests: 1, MinAge: time.Minute, MaxAge: time.Hour})
	collector := NewDownloadsCollector(nil, CollectorOpts{DownloadDetails: true, CollectTrackerInfo: true, TC: tc})

	assert.Equal(t, tracker.UnknownDomain, collector.getURLLabel(testHash))
}

func TestDownloadsCollector_getDownloadDetailCommands(t *testing.T) {
	t.Parallel()
	collector := NewDownloadsCollector(nil, CollectorOpts{})
	cmds := collector.getDownloadDetailCommands()
	assert.Equal(t, defaultActiveCommands, cmds)
}

func TestDownloadsCollector_Describe(t *testing.T) {
	t.Parallel()
	collector := NewDownloadsCollector(nil, CollectorOpts{DownloadDetails: true, DownloadMessages: true})
	ch := make(chan *prometheus.Desc)

	go func() {
		defer close(ch)
		collector.Describe(ch)
	}()

	var descs []string
	for d := range ch {
		descs = append(descs, d.String())
	}

	// Everything Collect can emit should be described, otherwise the two lists drift apart
	for _, want := range []*prometheus.Desc{collector.Downloads, collector.DownloadsError, collector.DownloadMessages} {
		assert.Contains(t, descs, want.String())
	}
}

func mockCountsSource() *MockDownloadsSource {
	ds := new(MockDownloadsSource)
	for _, view := range []string{"All", "Started", "Stopped", "Complete", "Incomplete", "Hashing", "Seeding", "Leeching", "Active"} {
		ds.On(view).Return([]string{testHash}, nil)
	}
	return ds
}

func gatheredNames(t *testing.T, c prometheus.Collector) []string {
	t.Helper()
	return slices.Collect(maps.Keys(gatheredCounts(t, c)))
}

func TestDownloadsCollector_Collect(t *testing.T) {
	t.Parallel()
	t.Run("total downloads is emitted without details", func(t *testing.T) {
		t.Parallel()
		collector := NewDownloadsCollector(mockCountsSource(), CollectorOpts{})

		assert.Contains(t, gatheredNames(t, collector), "rtorrent_downloads")
	})

	t.Run("total downloads is emitted with details", func(t *testing.T) {
		t.Parallel()
		ds := mockCountsSource()
		ds.On("DownloadWithDetails", defaultActiveCommands).Return([][]any{
			{testHash, testName, int64(100), int64(200), int64(300), int64(400), nil},
		}, nil)
		collector := NewDownloadsCollector(ds, CollectorOpts{DownloadDetails: true})

		assert.Contains(t, gatheredNames(t, collector), "rtorrent_downloads")
	})
}

func gatheredCounts(t *testing.T, c prometheus.Collector) map[string]float64 {
	t.Helper()
	reg := prometheus.NewPedanticRegistry()
	require.NoError(t, reg.Register(c))
	mfs, err := reg.Gather()
	require.NoError(t, err)

	counts := map[string]float64{}
	for _, mf := range mfs {
		counts[mf.GetName()] = mf.GetMetric()[0].GetGauge().GetValue()
	}
	delete(counts, "rtorrent_downloads_scrape_duration_seconds")
	return counts
}

func assertAllCounts(t *testing.T, c prometheus.Collector, want float64, msgAndArgs ...any) {
	t.Helper()
	counts := slices.Collect(maps.Values(gatheredCounts(t, c)))
	assert.Equal(t, slices.Repeat([]float64{want}, 9), counts, msgAndArgs...)
}

// viewSizeSource is separate from MockDownloadsSource so that we still cover sources that only have the lists
type viewSizeSource struct {
	*MockDownloadsSource
}

func (s viewSizeSource) ViewSize(_ context.Context, view string) (int, error) {
	args := s.Called(view)
	return args.Int(0), args.Error(1)
}

// viewSizesSource can also batch, like the real library does
type viewSizesSource struct {
	viewSizeSource
}

func (s viewSizesSource) ViewSizes(_ context.Context, views ...string) ([]int, error) {
	args := s.Called(views)
	return args.Get(0).([]int), args.Error(1)
}

// captureLogs swaps klog's global output, so tests that use it can't be parallel
func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	t.Cleanup(klog.CaptureState().Restore)
	var logs bytes.Buffer
	klog.LogToStderr(false)
	klog.SetOutput(&logs)
	return &logs
}

func TestDownloadsCollector_Collect_viewSizeFallback(t *testing.T) {
	tests := []struct {
		name      string
		view      any
		err       error
		batch     bool
		wantCalls int
	}{
		{"missing on the first view", mock.Anything, rtorrent.ErrUnsupportedMethod, false, 1},
		{"missing on a later view", "hashing", rtorrent.ErrUnsupportedMethod, false, 6},
		{"missing after the batch was too", mock.Anything, rtorrent.ErrUnsupportedMethod, true, 1},
		{"refused on the first view", mock.Anything, rtorrent.ErrMethodRefused, false, 1},
		{"refused on a later view", "leeching", rtorrent.ErrMethodRefused, false, 8},
		{"refused after the batch was too", mock.Anything, rtorrent.ErrMethodRefused, true, 1},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logs := captureLogs(t)
			ds := viewSizeSource{mockCountsSource()}
			// It only fails once, so asking again would show up as sizes of 99 instead of the lists' 1
			ds.On("ViewSize", tt.view).Return(0, fmt.Errorf("%w: fault", tt.err)).Once()
			ds.On("ViewSize", mock.Anything).Return(99, nil)
			collector := NewDownloadsCollector(ds, CollectorOpts{})
			if tt.batch {
				ds.On("ViewSizes", mock.Anything).Return([]int(nil), fmt.Errorf("%w: fault", tt.err)).Once()
				ds.On("ViewSizes", mock.Anything).Return(slices.Repeat([]int{50}, 9), nil)
				collector = NewDownloadsCollector(viewSizesSource{ds}, CollectorOpts{})
			}

			for _, scrape := range []string{"first scrape", "later scrape"} {
				assertAllCounts(t, collector, 1, scrape)
			}
			// Both scrapes together, so this stops at the failure and never asks again
			ds.AssertNumberOfCalls(t, "ViewSize", tt.wantCalls)
			if tt.batch {
				ds.AssertNumberOfCalls(t, "ViewSizes", 1)
			}

			lines := strings.Split(strings.TrimSpace(logs.String()), "\n")
			require.Len(t, lines, 1)
			assert.True(t, strings.HasPrefix(lines[0], "I"), "should log at Info: %s", lines[0])
			line := strings.ToLower(lines[0])
			assert.Contains(t, line, methodViewSize)
			if errors.Is(tt.err, rtorrent.ErrMethodRefused) {
				assert.Contains(t, line, "scgi")
				assert.Contains(t, line, "restart")
			} else {
				assert.NotContains(t, line, "scgi")
			}
		})
	}
}

func TestDownloadsCollector_Collect_viewSizesFallback(t *testing.T) {
	for _, batchErr := range []error{rtorrent.ErrUnsupportedMethod, rtorrent.ErrMethodRefused} {
		for verbosity, wantLogged := range map[string]int{"0": 0, "1": 1} {
			t.Run(fmt.Sprintf("%v at v=%s", batchErr, verbosity), func(t *testing.T) {
				logs := captureLogs(t)
				var level klog.Level
				require.NoError(t, level.Set(verbosity))
				ds := viewSizesSource{viewSizeSource{mockCountsSource()}}
				ds.On("ViewSizes", mock.Anything).Return([]int(nil), fmt.Errorf("%w: batch fault", batchErr)).Once()
				ds.On("ViewSizes", mock.Anything).Return(slices.Repeat([]int{50}, 9), nil)
				ds.On("ViewSize", mock.Anything).Return(99, nil)
				collector := NewDownloadsCollector(ds, CollectorOpts{})

				for _, scrape := range []string{"first scrape", "later scrape"} {
					assertAllCounts(t, collector, 99, scrape)
				}
				ds.AssertNumberOfCalls(t, "ViewSizes", 1)
				assert.Equal(t, wantLogged, strings.Count(logs.String(), "batch fault"), "logs: %s", logs)
				if verbosity == "0" {
					assert.Empty(t, logs.String())
				}
			})
		}
	}
}

func TestDownloadsCollector_Collect_viewSizeFallback_concurrent(t *testing.T) {
	const scrapes = 8
	single := viewSizeSource{mockCountsSource()}
	batch := viewSizesSource{viewSizeSource{mockCountsSource()}}
	// The delays let every scrape get refused before any of them has fallen back
	single.On("ViewSize", mock.Anything).After(10*time.Millisecond).Return(0, rtorrent.ErrMethodRefused)
	batch.On("ViewSize", mock.Anything).After(10*time.Millisecond).Return(0, rtorrent.ErrMethodRefused)
	batch.On("ViewSizes", mock.Anything).After(10*time.Millisecond).Return([]int(nil), rtorrent.ErrMethodRefused)

	for name, ds := range map[string]DownloadsSource{"single sizes": single, "batch": batch} {
		t.Run(name, func(t *testing.T) {
			logs := captureLogs(t)
			collector := NewDownloadsCollector(ds, CollectorOpts{})

			var wg sync.WaitGroup
			for range scrapes {
				wg.Go(func() {
					// Nine counts and the scrape duration
					ch := make(chan prometheus.Metric, 20)
					_, err := collector.collect(t.Context(), ch)
					assert.Len(t, ch, 10)
					assert.NoError(t, err)
				})
			}
			wg.Wait()

			assert.Equal(t, 1, strings.Count(logs.String(), "\n"), "should log once: %s", logs)
			if name == "batch" {
				batch.AssertCalled(t, "ViewSizes", mock.Anything)
			}
		})
	}
}

func TestDownloadsCollector_Collect_viewSizeError(t *testing.T) {
	t.Parallel()
	_, fixture := newFixtureSource(t, 1)
	_, errFault := fixture.ViewSize(t.Context(), "no-such-view")
	tests := []struct {
		name string
		err  error
	}{
		{"timeout", os.ErrDeadlineExceeded},
		{"fault -500", errFault},
		{"malformed reply", rtorrent.ErrBadData},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			require.Error(t, tt.err)
			ds := viewSizeSource{mockCountsSource()}
			ds.On("ViewSize", "seeding").Return(0, tt.err).Once()
			ds.On("ViewSize", mock.Anything).Return(99, nil)
			collector := NewDownloadsCollector(ds, CollectorOpts{})

			ch := make(chan prometheus.Metric, 20)
			desc, err := collector.collect(t.Context(), ch)
			require.ErrorIs(t, err, tt.err)
			assert.Equal(t, collector.DownloadsSeeding, desc)
			assert.Empty(t, ch)
			ds.AssertNotCalled(t, "All")

			// Only the failure was temporary, so we shouldn't have given up on view.size
			assertAllCounts(t, collector, 99)
		})
	}
}

func TestDownloadsCollector_Collect_viewSizesError(t *testing.T) {
	t.Parallel()
	_, fixture := newFixtureSource(t, 1)
	_, errFault := fixture.ViewSizes(t.Context(), "no-such-view")
	require.Error(t, errFault)
	tests := []struct {
		name  string
		sizes []int
		err   error
	}{
		{"timeout", nil, os.ErrDeadlineExceeded},
		{"fault -500", nil, errFault},
		{"malformed reply", nil, rtorrent.ErrBadData},
		{"too few sizes", slices.Repeat([]int{50}, 8), nil},
		{"too many sizes", slices.Repeat([]int{50}, 10), nil},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ds := viewSizesSource{viewSizeSource{mockCountsSource()}}
			ds.On("ViewSizes", mock.Anything).Return(tt.sizes, tt.err).Once()
			ds.On("ViewSizes", mock.Anything).Return(slices.Repeat([]int{50}, 9), nil)
			ds.On("ViewSize", mock.Anything).Return(99, nil)
			collector := NewDownloadsCollector(ds, CollectorOpts{})

			ch := make(chan prometheus.Metric, 20)
			desc, err := collector.collect(t.Context(), ch)
			require.Error(t, err)
			if tt.err != nil {
				require.ErrorIs(t, err, tt.err)
			}
			assert.Equal(t, collector.Downloads, desc)
			assert.Empty(t, ch)

			// The failure was temporary, so the next scrape should batch again
			assertAllCounts(t, collector, 50)
			ds.AssertNotCalled(t, "ViewSize", mock.Anything)
			ds.AssertNotCalled(t, "All")
		})
	}
}

func TestDownloadsCollector_Collect_listError(t *testing.T) {
	t.Parallel()
	ds := new(MockDownloadsSource)
	ds.On("Hashing").Return([]string{}, assert.AnError)
	for _, view := range []string{"All", "Started", "Stopped", "Complete", "Incomplete"} {
		ds.On(view).Return([]string{testHash}, nil)
	}
	collector := NewDownloadsCollector(ds, CollectorOpts{})

	ch := make(chan prometheus.Metric, 20)
	desc, err := collector.collect(t.Context(), ch)
	require.ErrorIs(t, err, assert.AnError)
	assert.Equal(t, collector.DownloadsHashing, desc)
	assert.Empty(t, ch)
}
