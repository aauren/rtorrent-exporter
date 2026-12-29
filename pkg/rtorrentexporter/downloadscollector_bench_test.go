package rtorrentexporter

import (
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/aauren/rtorrent/rtorrent"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	methodList      = "download_list"
	methodViewSize  = "view.size"
	methodMulticall = "system.multicall"
)

// The percentage of torrents in each view. No two are alike so that a swapped pair of gauges can't go unnoticed, and together they
// make the nine lists about as large as the ones a mostly seeding server sends.
var fixtureViews = map[string]int{
	"default": 100, "started": 98, "stopped": 2, "complete": 96, "incomplete": 4, "hashing": 1, "seeding": 95, "leeching": 3, "active": 97,
}

// rtorrentFixture keeps its replies by request body, so that repeating a scrape doesn't add the cost of rendering them to a benchmark
type rtorrentFixture struct {
	torrents    int
	unsupported []string
	mu          sync.Mutex
	replies     map[string]string

	requests      atomic.Int64
	responseBytes atomic.Int64
}

type xmlrpcValue struct {
	String  string        `xml:"string"`
	Items   []xmlrpcValue `xml:"array>data>value"`
	Members []struct {
		Name  string      `xml:"name"`
		Value xmlrpcValue `xml:"value"`
	} `xml:"struct>member"`
}

func newFixtureSource(tb testing.TB, torrents int, unsupported ...string) (*rtorrentFixture, *rtorrent.DownloadService) {
	tb.Helper()
	f := &rtorrentFixture{torrents: torrents, unsupported: unsupported, replies: map[string]string{}}
	srv := httptest.NewServer(f)
	tb.Cleanup(srv.Close)
	client, err := rtorrent.New(srv.URL, srv.Client().Transport)
	require.NoError(tb, err)
	tb.Cleanup(func() { _ = client.Close() })
	return f, &rtorrent.DownloadService{C: client}
}

func (f *rtorrentFixture) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	reply, ok := f.replies[string(body)]
	if !ok {
		var req struct {
			Method string        `xml:"methodName"`
			Params []xmlrpcValue `xml:"params>param>value"`
		}
		if err := xml.Unmarshal(body, &req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		value, isFault := f.call(req.Method, req.Params)
		if isFault {
			reply = "<fault><value>" + value + "</value></fault>"
		} else {
			reply = "<params><param><value>" + value + "</value></param></params>"
		}
		reply = `<?xml version="1.0"?><methodResponse>` + reply + "</methodResponse>"
		f.replies[string(body)] = reply
	}

	f.requests.Add(1)
	f.responseBytes.Add(int64(len(reply)))
	w.Header().Set("Content-Type", "text/xml")
	w.Header().Set("Content-Length", strconv.Itoa(len(reply)))
	_, _ = io.WriteString(w, reply)
}

func (f *rtorrentFixture) call(method string, params []xmlrpcValue) (string, bool) {
	if slices.Contains(f.unsupported, method) {
		return xmlrpcFault(-506, "method '"+method+"' not defined"), true
	}
	if method == methodMulticall {
		return f.multicall(params[0].Items), false
	}

	// The first param is always an empty target, and only download_list lets us leave out the view that follows it
	var view string
	if len(params) > 1 {
		view = params[1].String
	} else if method == methodList {
		view = "default"
	}
	percent, ok := fixtureViews[view]
	if !ok {
		return xmlrpcFault(-500, "Could not find view: "+view), true
	}
	size := f.torrents * percent / 100

	switch method {
	case methodList:
		return xmlrpcArray(size, func(i int) string { return fixtureDetail(cmdHash, i) }), false
	case methodViewSize:
		return fmt.Sprintf("<i8>%d</i8>", size), false
	case "d.multicall2":
		cmds := params[2:]
		return xmlrpcArray(size, func(i int) string {
			return xmlrpcArray(len(cmds), func(j int) string { return fixtureDetail(cmds[j].String, i) })
		}), false
	default:
		return xmlrpcFault(-506, "method '"+method+"' not defined"), true
	}
}

func (f *rtorrentFixture) multicall(calls []xmlrpcValue) string {
	return xmlrpcArray(len(calls), func(i int) string {
		var method string
		var params []xmlrpcValue
		for _, m := range calls[i].Members {
			if m.Name == "methodName" {
				method = m.Value.String
			} else {
				params = m.Value.Items
			}
		}
		value, isFault := f.call(method, params)
		if isFault {
			return value
		}
		// Unlike a fault, a success gets wrapped in an array of its own
		return xmlrpcArray(1, func(int) string { return value })
	})
}

func xmlrpcFault(code int, msg string) string {
	return fmt.Sprintf("<struct><member><name>faultCode</name><value><i8>%d</i8></value></member>"+
		"<member><name>faultString</name><value><string>%s</string></value></member></struct>", code, msg)
}

func xmlrpcArray(n int, item func(int) string) string {
	var sb strings.Builder
	sb.WriteString("<array><data>")
	for i := range n {
		sb.WriteString("<value>" + item(i) + "</value>")
	}
	sb.WriteString("</data></array>")
	return sb.String()
}

func fixtureDetail(cmd string, i int) string {
	switch cmd {
	case cmdHash:
		return fmt.Sprintf("<string>%040X</string>", i)
	case cmdName:
		return fmt.Sprintf("<string>synthetic-torrent-%05d</string>", i)
	case cmdMessage:
		if i%50 == 0 {
			return "<string>Tracker: [Synthetic failure]</string>"
		}
		return "<string></string>"
	default:
		// Everything else we ask for is a counter
		return fmt.Sprintf("<i8>%d</i8>", 1_000_000_000+i)
	}
}

func TestDownloadsCollector_Collect_countsByView(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		unsupported []string
	}{
		{name: "every method supported"},
		{name: "only lists supported", unsupported: []string{methodViewSize, methodMulticall}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, ds := newFixtureSource(t, 100, tt.unsupported...)
			reg := prometheus.NewPedanticRegistry()
			require.NoError(t, reg.Register(NewDownloadsCollector(ds, CollectorOpts{})))
			mfs, err := reg.Gather()
			require.NoError(t, err)

			got := map[string]float64{}
			for _, mf := range mfs {
				got[mf.GetName()] = mf.GetMetric()[0].GetGauge().GetValue()
			}
			delete(got, "rtorrent_downloads_scrape_duration_seconds")

			assert.Equal(t, map[string]float64{
				"rtorrent_downloads":            100,
				"rtorrent_downloads_started":    98,
				"rtorrent_downloads_stopped":    2,
				"rtorrent_downloads_complete":   96,
				"rtorrent_downloads_incomplete": 4,
				"rtorrent_downloads_hashing":    1,
				"rtorrent_downloads_seeding":    95,
				"rtorrent_downloads_leeching":   3,
				"rtorrent_downloads_active":     97,
			}, got)
		})
	}
}

func BenchmarkDownloadsCollector_Collect(b *testing.B) {
	paths := []struct {
		name string
		opts CollectorOpts
	}{
		{"counts", CollectorOpts{}},
		{"details", CollectorOpts{DownloadDetails: true}},
	}

	for _, path := range paths {
		for _, torrents := range []int{100, 1_400, 10_000} {
			b.Run(fmt.Sprintf("%s/torrents=%d", path.name, torrents), func(b *testing.B) {
				f, ds := newFixtureSource(b, torrents)
				collector := NewDownloadsCollector(ds, path.opts)
				ch := make(chan prometheus.Metric, 1_000)
				defer close(ch)
				go func() {
					for range ch {
					}
				}()

				// The first scrape renders every reply, so we keep it out of the measurements
				_, err := collector.collect(ch)
				require.NoError(b, err)
				f.requests.Store(0)
				f.responseBytes.Store(0)

				b.ReportAllocs()
				for b.Loop() {
					if _, err := collector.collect(ch); err != nil {
						b.Fatal(err)
					}
				}
				b.ReportMetric(float64(f.requests.Load())/float64(b.N), "requests/scrape")
				b.ReportMetric(float64(f.responseBytes.Load())/float64(b.N), "response-bytes/scrape")
			})
		}
	}
}
