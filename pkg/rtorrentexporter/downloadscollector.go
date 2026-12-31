package rtorrentexporter

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync/atomic"
	"time"

	"github.com/aauren/rtorrent-exporter/pkg/rtorrentexporter/tracker"
	"github.com/aauren/rtorrent/rtorrent"
	"github.com/prometheus/client_golang/prometheus"
	klog "k8s.io/klog/v2"
)

var (
	_ DownloadsSource  = &rtorrent.DownloadService{}
	_ viewSizer        = &rtorrent.DownloadService{}
	_ batchedViewSizer = &rtorrent.DownloadService{}
)

// A DownloadsSource retrieves downloads information from rTorrent. *rtorrent.DownloadService
// implements it. A source may also have ViewSizes(ctx, views ...string) ([]int, error), which returns
// one size per view in the order given, and ViewSize(ctx, view string) (int, error). We try ViewSizes
// first, then ViewSize, because they're cheaper than counting the lists, which we fall back to
// when rTorrent doesn't support those or refuses them.
type DownloadsSource interface {
	All(ctx context.Context) ([]string, error)
	Started(ctx context.Context) ([]string, error)
	Stopped(ctx context.Context) ([]string, error)
	Complete(ctx context.Context) ([]string, error)
	Incomplete(ctx context.Context) ([]string, error)
	Hashing(ctx context.Context) ([]string, error)
	Seeding(ctx context.Context) ([]string, error)
	Leeching(ctx context.Context) ([]string, error)
	Active(ctx context.Context) ([]string, error)
	DownloadWithDetails(ctx context.Context, commands []string) ([][]any, error)

	BaseFilename(ctx context.Context, infoHash string) (string, error)
	DownloadRate(ctx context.Context, infoHash string) (int, error)
	DownloadTotal(ctx context.Context, infoHash string) (int, error)
	UploadRate(ctx context.Context, infoHash string) (int, error)
	UploadTotal(ctx context.Context, infoHash string) (int, error)
}

// viewSizer is an optional method that a DownloadsSource may also have
type viewSizer interface {
	ViewSize(ctx context.Context, view string) (int, error)
}

// batchedViewSizer is an optional method that gets the size of every view in one request
type batchedViewSizer interface {
	ViewSizes(ctx context.Context, views ...string) ([]int, error)
}

// A DownloadsCollector is a Prometheus collector for metrics regarding rTorrent
// downloads.
type DownloadsCollector struct {
	// Downloads metrics, these are mostly counts of the various states of downloads
	Downloads           *prometheus.Desc
	DownloadsStarted    *prometheus.Desc
	DownloadsStopped    *prometheus.Desc
	DownloadsComplete   *prometheus.Desc
	DownloadsIncomplete *prometheus.Desc
	DownloadsHashing    *prometheus.Desc
	DownloadsSeeding    *prometheus.Desc
	DownloadsLeeching   *prometheus.Desc
	DownloadsActive     *prometheus.Desc
	// This one requires download details to be collected, but is otherwise also a simple count
	DownloadsError *prometheus.Desc

	// Download details metrics, these are the actual download rates and totals
	DownloadRateBytes  *prometheus.Desc
	DownloadTotalBytes *prometheus.Desc
	UploadRateBytes    *prometheus.Desc
	UploadTotalBytes   *prometheus.Desc

	// Download messages, these are the messages that come from the tracker
	DownloadMessages *prometheus.Desc

	// DownloadsScrapeDurationSeconds mirrors the "Finished collecting downloads metrics" log line as a real metric.
	DownloadsScrapeDurationSeconds *prometheus.Desc

	// Tracker cache health metrics, sourced from tracker.Cacher.Stats().
	TrackerCacheFetchRequestsDropped *prometheus.Desc
	TrackerCacheFetchQueueLength     *prometheus.Desc
	TrackerCacheCheckQueueLength     *prometheus.Desc
	TrackerCacheEntries              *prometheus.Desc
	TrackerCacheErrorEntries         *prometheus.Desc

	// detailDescs maps each download detail command that carries a plain int64 counter to the metric it feeds, so that parsing a
	// download's details is a lookup rather than a case per command. cmdMessage is deliberately absent because it needs real handling.
	detailDescs map[string]*prometheus.Desc

	// DownloadsSource is the source from which we get the downloads, this is typically provided by a facade or the rtorrent library
	ds DownloadsSource

	// batchUnavailable is set once rTorrent turns down the batched view sizes, so that later scrapes don't waste a request on them
	batchUnavailable atomic.Bool

	// viewSizeUnavailable is set once rTorrent turns down view.size, so that later scrapes don't waste a request on it
	viewSizeUnavailable atomic.Bool

	// CollectorOpts are the options that the collector was created with
	collectOpts *CollectorOpts
}

type CollectorOpts struct {
	DownloadDetails    bool
	DownloadMessages   bool
	CollectTrackerInfo bool
	TC                 *tracker.Cacher
}

// The rTorrent XML-RPC commands that we send when asking for download details
const (
	cmdHash      = "d.hash="
	cmdName      = "d.name="
	cmdDownRate  = "d.down.rate="
	cmdDownTotal = "d.down.total="
	cmdUpRate    = "d.up.rate="
	cmdUpTotal   = "d.up.total="
	cmdMessage   = "d.message="
)

// The names of the rTorrent views that we count downloads in
const (
	viewDefault    = "default"
	viewStarted    = "started"
	viewStopped    = "stopped"
	viewComplete   = "complete"
	viewIncomplete = "incomplete"
	viewHashing    = "hashing"
	viewSeeding    = "seeding"
	viewLeeching   = "leeching"
	viewActive     = "active"
)

var (
	hashOnlyCommand = []string{cmdHash}
	// d.name= is used instead of d.base_filename= because base_filename requires the download's file list to be loaded (the
	// download must be "open"), and rTorrent can fail that lookup for a stopped, still-hashing, or metadata-less magnet
	// download. d.name= just returns the stored name field and doesn't have that dependency.
	defaultActiveCommands = []string{cmdHash, cmdName, cmdDownRate, cmdDownTotal, cmdUpRate, cmdUpTotal, cmdMessage}
)

// ErrHashConversion is what a caller gets when rTorrent hands back something other than a string where an info hash was expected. It
// escapes as far as PreWarmCaches, so it's worth being matchable
var ErrHashConversion = errors.New("failed to convert torrent hash to string")

// Verify that DownloadsCollector implements the prometheus.Collector interface.
var _ prometheus.Collector = &DownloadsCollector{}

// NewDownloadsCollector creates a new DownloadsCollector which collects metrics
// regarding rTorrent downloads.
func NewDownloadsCollector(ds DownloadsSource, collectorOpts CollectorOpts) *DownloadsCollector {
	const subsystem = "downloads"

	labels := []string{"info_hash", "name"}
	if collectorOpts.CollectTrackerInfo {
		labels = append(labels, "tracker")
	}

	downCollector := &DownloadsCollector{
		Downloads: prometheus.NewDesc(
			// Subsystem is used as name so we get "rtorrent_downloads"
			prometheus.BuildFQName(namespace, "", subsystem),
			"Total number of downloads.",
			nil,
			nil,
		),

		DownloadsStarted: prometheus.NewDesc(
			prometheus.BuildFQName(namespace, subsystem, "started"),
			"Number of started downloads.",
			nil,
			nil,
		),

		DownloadsStopped: prometheus.NewDesc(
			prometheus.BuildFQName(namespace, subsystem, "stopped"),
			"Number of stopped downloads.",
			nil,
			nil,
		),

		DownloadsComplete: prometheus.NewDesc(
			prometheus.BuildFQName(namespace, subsystem, "complete"),
			"Number of complete downloads.",
			nil,
			nil,
		),

		DownloadsIncomplete: prometheus.NewDesc(
			prometheus.BuildFQName(namespace, subsystem, "incomplete"),
			"Number of incomplete downloads.",
			nil,
			nil,
		),

		DownloadsHashing: prometheus.NewDesc(
			prometheus.BuildFQName(namespace, subsystem, "hashing"),
			"Number of hashing downloads.",
			nil,
			nil,
		),

		DownloadsSeeding: prometheus.NewDesc(
			prometheus.BuildFQName(namespace, subsystem, "seeding"),
			"Number of seeding downloads.",
			nil,
			nil,
		),

		DownloadsLeeching: prometheus.NewDesc(
			prometheus.BuildFQName(namespace, subsystem, "leeching"),
			"Number of leeching downloads.",
			nil,
			nil,
		),

		DownloadsActive: prometheus.NewDesc(
			prometheus.BuildFQName(namespace, subsystem, "active"),
			"Number of active downloads.",
			nil,
			nil,
		),

		DownloadsScrapeDurationSeconds: prometheus.NewDesc(
			prometheus.BuildFQName(namespace, subsystem, "scrape_duration_seconds"),
			"How long the last downloads scrape took to complete.",
			nil,
			nil,
		),

		ds: ds,

		collectOpts: &collectorOpts,
	}

	if downCollector.collectOpts.CollectTrackerInfo {
		const trackerSubsystem = "tracker_cache"

		downCollector.TrackerCacheFetchRequestsDropped = prometheus.NewDesc(
			prometheus.BuildFQName(namespace, trackerSubsystem, "fetch_requests_dropped_total"),
			"Number of tracker fetch requests dropped because the fetcher queue was full.",
			[]string{"reason"},
			nil,
		)

		downCollector.TrackerCacheFetchQueueLength = prometheus.NewDesc(
			prometheus.BuildFQName(namespace, trackerSubsystem, "fetch_queue_length"),
			"Current number of requests queued for a tracker fetcher to pick up.",
			nil,
			nil,
		)

		downCollector.TrackerCacheCheckQueueLength = prometheus.NewDesc(
			prometheus.BuildFQName(namespace, trackerSubsystem, "check_queue_length"),
			"Current number of requests queued for a never-before-cached tracker to be checked against the cache.",
			nil,
			nil,
		)

		downCollector.TrackerCacheEntries = prometheus.NewDesc(
			prometheus.BuildFQName(namespace, trackerSubsystem, "entries"),
			"Number of trackers currently held in the positive cache.",
			nil,
			nil,
		)

		downCollector.TrackerCacheErrorEntries = prometheus.NewDesc(
			prometheus.BuildFQName(namespace, trackerSubsystem, "error_entries"),
			"Number of trackers currently held in the negative (error) cache.",
			nil,
			nil,
		)
	}

	if downCollector.collectOpts.DownloadDetails {
		downCollector.DownloadRateBytes = prometheus.NewDesc(
			prometheus.BuildFQName(namespace, subsystem, "download_rate_bytes"),
			"Current download rate in bytes.",
			labels,
			nil,
		)

		downCollector.DownloadTotalBytes = prometheus.NewDesc(
			prometheus.BuildFQName(namespace, subsystem, "download_total_bytes"),
			"Total Bytes downloaded.",
			labels,
			nil,
		)

		downCollector.UploadRateBytes = prometheus.NewDesc(
			prometheus.BuildFQName(namespace, subsystem, "upload_rate_bytes"),
			"Current upload rate in bytes.",
			labels,
			nil,
		)

		downCollector.UploadTotalBytes = prometheus.NewDesc(
			prometheus.BuildFQName(namespace, subsystem, "upload_total_bytes"),
			"Total Bytes uploaded.",
			labels,
			nil,
		)

		// As errors are reflected by evaluating the details that come from downloads, we're only able to get them if we're collecting,
		// but otherwise this metric is a lot more similar to the view based ones above.
		downCollector.DownloadsError = prometheus.NewDesc(
			prometheus.BuildFQName(namespace, subsystem, "error"),
			"Number of downloads with tracker errors.",
			nil,
			nil,
		)

		downCollector.detailDescs = map[string]*prometheus.Desc{
			cmdDownRate:  downCollector.DownloadRateBytes,
			cmdDownTotal: downCollector.DownloadTotalBytes,
			cmdUpRate:    downCollector.UploadRateBytes,
			cmdUpTotal:   downCollector.UploadTotalBytes,
		}
	}

	if downCollector.collectOpts.DownloadMessages {
		// Concat rather than append, because append would write "message" into labels' spare capacity, which is shared with every
		// other user of labels
		msgLabels := slices.Concat(labels, []string{"message"})
		downCollector.DownloadMessages = prometheus.NewDesc(
			prometheus.BuildFQName(namespace, subsystem, "messages"),
			"Tracker messages for downloads.",
			msgLabels,
			nil,
		)
	}

	return downCollector
}

// collect begins a metrics collection task for all metrics related to rTorrent
// downloads.
func (c *DownloadsCollector) collect(ctx context.Context, ch chan<- prometheus.Metric) (*prometheus.Desc, error) {
	started := time.Now()
	klog.V(1).Info("Collecting downloads metrics")
	if desc, err := c.collectDownloadCounts(ctx, ch); err != nil {
		return desc, err
	}

	if c.collectOpts.DownloadDetails {
		klog.V(1).Info("Collecting download details metrics")
		if desc, err := c.collectDownloadDetails(ctx, ch); err != nil {
			return desc, err
		}
	}

	if c.collectOpts.CollectTrackerInfo && c.collectOpts.TC != nil {
		c.collectTrackerCacheStats(ch)
	}

	elapsed := time.Since(started)
	klog.V(1).Infof("Finished collecting downloads metrics in %v", elapsed)
	ch <- prometheus.MustNewConstMetric(c.DownloadsScrapeDurationSeconds, prometheus.GaugeValue, elapsed.Seconds())
	return nil, nil
}

// collectTrackerCacheStats reports the tracker cacher's queue depths and drop counters as metrics.
func (c *DownloadsCollector) collectTrackerCacheStats(ch chan<- prometheus.Metric) {
	stats := c.collectOpts.TC.Stats()

	ch <- prometheus.MustNewConstMetric(c.TrackerCacheFetchRequestsDropped, prometheus.CounterValue,
		float64(stats.DroppedCacheCheckRequests), "cache_check")
	ch <- prometheus.MustNewConstMetric(c.TrackerCacheFetchRequestsDropped, prometheus.CounterValue,
		float64(stats.DroppedStaleRefreshRequests), "stale_refresh")
	ch <- prometheus.MustNewConstMetric(c.TrackerCacheFetchQueueLength, prometheus.GaugeValue, float64(stats.FetchQueueLength))
	ch <- prometheus.MustNewConstMetric(c.TrackerCacheCheckQueueLength, prometheus.GaugeValue, float64(stats.CacheCheckQueueLength))
	ch <- prometheus.MustNewConstMetric(c.TrackerCacheEntries, prometheus.GaugeValue, float64(stats.CacheSize))
	ch <- prometheus.MustNewConstMetric(c.TrackerCacheErrorEntries, prometheus.GaugeValue, float64(stats.CacheErrorSize))
}

// downloadView ties an rTorrent view to the metric that reports how many downloads are in it
type downloadView struct {
	desc *prometheus.Desc
	name string
	list func(context.Context) ([]string, error)
}

// collectDownloadCounts collects metrics which track number of downloads in various possible states.
func (c *DownloadsCollector) collectDownloadCounts(ctx context.Context, ch chan<- prometheus.Metric) (*prometheus.Desc, error) {
	views := []downloadView{
		{c.Downloads, viewDefault, c.ds.All},
		{c.DownloadsStarted, viewStarted, c.ds.Started},
		{c.DownloadsStopped, viewStopped, c.ds.Stopped},
		{c.DownloadsComplete, viewComplete, c.ds.Complete},
		{c.DownloadsIncomplete, viewIncomplete, c.ds.Incomplete},
		{c.DownloadsHashing, viewHashing, c.ds.Hashing},
		{c.DownloadsSeeding, viewSeeding, c.ds.Seeding},
		{c.DownloadsLeeching, viewLeeching, c.ds.Leeching},
		{c.DownloadsActive, viewActive, c.ds.Active},
	}

	// We gather every count before emitting any of them so that a failure part way through doesn't leave the scrape holding a
	// half-populated set
	counts, desc, err := c.countDownloads(ctx, views)
	if err != nil {
		return desc, err
	}

	for i, v := range views {
		ch <- prometheus.MustNewConstMetric(v.desc, prometheus.GaugeValue, float64(counts[i]))
	}

	return nil, nil
}

// countDownloads returns one count per view, using the cheapest way that rTorrent allows. On an error, it also returns the desc of
// the view that failed, or Downloads if it was the whole batch.
func (c *DownloadsCollector) countDownloads(ctx context.Context, views []downloadView) ([]int, *prometheus.Desc, error) {
	if bs, ok := c.ds.(batchedViewSizer); ok && !c.batchUnavailable.Load() {
		counts, err := countFromBatch(ctx, bs, views)
		if err == nil {
			return counts, nil, nil
		}
		if !isMethodUnavailable(err) {
			return nil, c.Downloads, err
		}
		c.giveUpOnBatch(err)
	}

	if vs, ok := c.ds.(viewSizer); ok && !c.viewSizeUnavailable.Load() {
		counts, desc, err := countFromViewSizes(ctx, vs, views)
		if !isMethodUnavailable(err) {
			return counts, desc, err
		}
		c.giveUpOnViewSize(err)
	}

	return countFromLists(ctx, views)
}

// isMethodUnavailable tells us whether to give up on a method. Any other error may well be temporary, so we surface those instead.
func isMethodUnavailable(err error) bool {
	return errors.Is(err, rtorrent.ErrUnsupportedMethod) || errors.Is(err, rtorrent.ErrMethodRefused)
}

// countFromBatch asks rTorrent for the sizes of all the views at once
func countFromBatch(ctx context.Context, bs batchedViewSizer, views []downloadView) ([]int, error) {
	names := make([]string, len(views))
	for i, v := range views {
		names[i] = v.name
	}

	counts, err := bs.ViewSizes(ctx, names...)
	if err != nil {
		return nil, err
	}
	// Sizes are matched to their views by position, so the wrong number of them would panic or misattribute counts
	if len(counts) != len(views) {
		return nil, fmt.Errorf("expected %d view sizes but got %d", len(views), len(counts))
	}
	return counts, nil
}

// countFromViewSizes asks rTorrent for the size of each view
func countFromViewSizes(ctx context.Context, vs viewSizer, views []downloadView) ([]int, *prometheus.Desc, error) {
	counts := make([]int, len(views))
	for i, v := range views {
		size, err := vs.ViewSize(ctx, v.name)
		if err != nil {
			return nil, v.desc, err
		}
		counts[i] = size
	}
	return counts, nil, nil
}

// countFromLists fetches the hashes of every download in each view just to count them
func countFromLists(ctx context.Context, views []downloadView) ([]int, *prometheus.Desc, error) {
	counts := make([]int, len(views))
	for i, v := range views {
		entries, err := v.list(ctx)
		if err != nil {
			return nil, v.desc, err
		}
		counts[i] = len(entries)
	}
	return counts, nil, nil
}

// giveUpOnBatch makes later scrapes skip the batch. It only logs at -v=1 because single sizes are still cheap, and if those don't
// work either then giveUpOnViewSize tells the user.
func (c *DownloadsCollector) giveUpOnBatch(err error) {
	// Concurrent scrapes can all get here, but only the first one should log
	if c.batchUnavailable.CompareAndSwap(false, true) {
		klog.V(1).Infof("Couldn't get the view sizes in one request, so we won't batch them anymore. The error was: %v", err)
	}
}

// giveUpOnViewSize makes later scrapes count from the lists, and tells the user why
func (c *DownloadsCollector) giveUpOnViewSize(err error) {
	// Concurrent scrapes can all get here, but only the first one should log
	if !c.viewSizeUnavailable.CompareAndSwap(false, true) {
		return
	}

	if errors.Is(err, rtorrent.ErrMethodRefused) {
		klog.Infof("rTorrent refused view.size on this connection, so we're counting downloads from the full lists, which is slower. "+
			"This usually means that the address goes through ruTorrent. To avoid it, point the exporter straight at rTorrent's SCGI socket "+
			"with an scgi:// address, or at a web server location that passes to it, and restrict who can reach either one because they "+
			"allow running commands as rTorrent's user. rTorrent v0.16.10 and v0.16.11 can also refuse a connection by mistake, which "+
			"upgrading rTorrent fixes. Restart the exporter after either change. The error was: %v", err)
		return
	}
	klog.Infof("view.size isn't available from this rTorrent, so we're counting downloads from the full lists until the exporter "+
		"restarts. If you upgrade rTorrent, restart the exporter afterwards. The error was: %v", err)
}

// collectDownloadDetails collects information about active downloads, which are uploading and/or downloading data.
func (c *DownloadsCollector) collectDownloadDetails(ctx context.Context, ch chan<- prometheus.Metric) (*prometheus.Desc, error) {
	cmds := c.getDownloadDetailCommands()

	all, err := c.ds.DownloadWithDetails(ctx, cmds)
	if err != nil {
		// Report under a desc this path owns, the counts path has already emitted DownloadsActive by now
		return c.DownloadRateBytes, err
	}

	failedDownloads := 0

	// Here active should be a slice of slices, where each inner slice looks like:
	// [hash, name, down.rate, down.total, up.rate, up.total]
	for _, a := range all {
		hadErrorMessage, err := c.parseDownloadDetailsMetrics(a, cmds, ch)
		if err != nil {
			klog.Errorf("failed to parse download details metrics: %v", err)
		}
		if hadErrorMessage {
			failedDownloads++
		}
	}

	// Finally emit the total number of errored downloads
	ch <- prometheus.MustNewConstMetric(
		c.DownloadsError,
		prometheus.GaugeValue,
		float64(failedDownloads),
	)

	return nil, nil
}

// parseDownloadDetailsMetrics parses the metrics for a single download and sends them to the provided channel.
func (c *DownloadsCollector) parseDownloadDetailsMetrics(a []any, cmds []string, ch chan<- prometheus.Metric) (bool, error) {
	// Every value is matched to its command by position, so a row of the wrong length would panic or silently misattribute values
	if len(a) != len(cmds) {
		return false, fmt.Errorf("expected %d values for download details but got %d", len(cmds), len(a))
	}

	labels, err := c.gatherDownloadDetailLabels(a)
	if err != nil {
		return false, err
	}

	// collect metrics starting without hash or name (starting at index 2 and beyond), cannot put this directly in range because it creates
	// a new slice starting with index 0 which makes it not able to match the correct command
	abbrA := a[2:]
	abbrCommands := cmds[2:]

	errorMessage := false

	for idx, v := range abbrA {
		switch cmd := abbrCommands[idx]; cmd {
		case cmdMessage:
			// If there are no messages, then just continue
			if v == nil {
				continue
			}

			msg, ok := v.(string)
			if !ok {
				return errorMessage, errors.New("failed to convert Download Message")
			}

			// Excluding message Tried all trackers taken from rutorrent code base as a general exclusion for a tracker message that doesn't
			// really mean that there is an error.
			if msg == "" || msg == "Tracker: [Tried all trackers.]" {
				continue
			}

			// Unfortunately, rtorrent doesn't actually give us a good way of tracking errors, so we have to assume that if there is a
			// tracker message then it has an error
			errorMessage = true

			// Only emit the actual message as a metric if the user has instructed us to do so
			if c.collectOpts.DownloadMessages {
				// Same aliasing reason as in NewDownloadsCollector, labels is shared by every metric this loop emits, so the
				// message label needs its own backing array
				msgLabels := slices.Concat(labels, []string{msg})
				ch <- prometheus.MustNewConstMetric(
					c.DownloadMessages,
					prometheus.GaugeValue,
					1,
					msgLabels...,
				)
			}
		default:
			// Anything else is a plain int64 counter, and the only thing that varies is which metric it lands on. A command we
			// have no metric for isn't an error, it just means we asked rTorrent for something we don't export.
			desc, ok := c.detailDescs[cmd]
			if !ok {
				continue
			}

			count, ok := v.(int64)
			if !ok {
				return errorMessage, fmt.Errorf("failed to convert the value of %s to an int64", cmd)
			}
			ch <- prometheus.MustNewConstMetric(
				desc,
				prometheus.GaugeValue,
				float64(count),
				labels...,
			)
		}
	}

	return errorMessage, nil
}

// gatherDownloadDetailLabels gathers the labels for a single download.
func (c *DownloadsCollector) gatherDownloadDetailLabels(torSlice []any) ([]string, error) {
	if len(torSlice) < 2 {
		return nil, fmt.Errorf("expected at least a hash and name in download details but got %d values", len(torSlice))
	}

	hash, ok := torSlice[0].(string)
	if !ok {
		return nil, ErrHashConversion
	}
	name, ok := torSlice[1].(string)
	if !ok {
		return nil, fmt.Errorf("failed to convert torrent name to string, for hash: %s", hash)
	}
	labels := []string{
		hash,
		name,
	}

	// Add the tracker URL to the labels if it is available, otherwise add "unknown" and continue despite errors
	if c.collectOpts.CollectTrackerInfo {
		url := c.getURLLabel(hash)
		labels = append(labels, url)
	}

	return labels, nil
}

// getURLLabel gets the URL label for a given hash.
func (c *DownloadsCollector) getURLLabel(hash string) string {
	t := c.collectOpts.TC.GetTrackerFromCacheNonBlocking(rtorrent.NewTrackerNoIndex(hash))
	// Same value the cacher uses when it can't work out a domain, so a miss doesn't split the series
	if t == nil {
		return tracker.UnknownDomain
	}

	return t.SubstitutedDomain
}

// getDownloadDetailCommands returns the commands to be used for gathering download details.
func (c *DownloadsCollector) getDownloadDetailCommands() []string {
	return defaultActiveCommands
}

// PreWarmCache pre-warms the tracker cache using the hashes of the current downloads.
func (c *DownloadsCollector) PreWarmCache(ctx context.Context) error {
	// If we're not configured for collecting tracker information, then turn this warming step into a noop
	if !c.collectOpts.CollectTrackerInfo {
		return nil
	}

	// Find all of the hashes for the current downloads
	allDownHashes, err := c.ds.DownloadWithDetails(ctx, hashOnlyCommand)
	if err != nil {
		return fmt.Errorf("encountered error getting download hashes: %w", err)
	}

	for _, hash := range allDownHashes {
		// Attempt to get the hash out of the slice
		h, ok := hash[0].(string)
		if !ok {
			return ErrHashConversion
		}

		// Send cache request
		c.collectOpts.TC.GetTrackerFromCacheNonBlocking(rtorrent.NewTrackerNoIndex(h))
	}

	return nil
}

// Describe sends the descriptors of each metric over to the provided channel.
// The corresponding metric values are sent separately.
func (c *DownloadsCollector) Describe(ch chan<- *prometheus.Desc) {
	ds := []*prometheus.Desc{
		c.Downloads,
		c.DownloadsStarted,
		c.DownloadsStopped,
		c.DownloadsComplete,
		c.DownloadsIncomplete,
		c.DownloadsHashing,
		c.DownloadsSeeding,
		c.DownloadsLeeching,
		c.DownloadsActive,
		c.DownloadsScrapeDurationSeconds,
	}

	if c.collectOpts.DownloadDetails {
		ds = append(ds,
			c.DownloadRateBytes,
			c.DownloadTotalBytes,
			c.UploadRateBytes,
			c.UploadTotalBytes,
			c.DownloadsError,
		)
	}

	// Messages are only ever emitted from the details path, so they need both switches on
	if c.collectOpts.DownloadDetails && c.collectOpts.DownloadMessages {
		ds = append(ds, c.DownloadMessages)
	}

	if c.collectOpts.CollectTrackerInfo {
		ds = append(ds,
			c.TrackerCacheFetchRequestsDropped,
			c.TrackerCacheFetchQueueLength,
			c.TrackerCacheCheckQueueLength,
			c.TrackerCacheEntries,
			c.TrackerCacheErrorEntries,
		)
	}

	for _, d := range ds {
		ch <- d
	}
}

// Collect sends the metric values for each metric pertaining to the rTorrent
// downloads to the provided prometheus Metric channel.
func (c *DownloadsCollector) Collect(ch chan<- prometheus.Metric) {
	c.CollectWithContext(context.Background(), ch)
}

// CollectWithContext does the same as Collect, but stops waiting on rTorrent once ctx is done.
func (c *DownloadsCollector) CollectWithContext(ctx context.Context, ch chan<- prometheus.Metric) {
	if desc, err := c.collect(ctx, ch); err != nil {
		klog.Errorf("[ERROR] failed collecting download metric %v: %v", desc, err)
		ch <- prometheus.NewInvalidMetric(desc, err)
		return
	}
}
