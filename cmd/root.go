package cmd

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	nethttp "net/http"
	"net/http/pprof"
	"os"
	"os/signal"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/aauren/rtorrent-exporter/pkg/rtorrentexporter"
	"github.com/aauren/rtorrent-exporter/pkg/rtorrentexporter/config"
	"github.com/aauren/rtorrent-exporter/pkg/rtorrentexporter/http"
	"github.com/aauren/rtorrent-exporter/pkg/rtorrentexporter/tracker"
	"github.com/aauren/rtorrent/rtorrent"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
	"k8s.io/klog/v2"
)

const (
	// We bind every interface rather than localhost, because this is most often run inside a container where a localhost-only listener
	// would be unreachable through the port mapping
	pprofAddr              = "0.0.0.0:6060"
	pprofReadHeaderTimeout = 10 * time.Second
)

var (
	// Used for cobra / viper configuration
	cfgFile     string
	writeConfig bool

	rootCmd = &cobra.Command{
		Use:   "rtorrent-exporter",
		Short: "A Prometheus exporter for rTorrent",
		Long: `A Prometheus exporter for rTorrent that collects metrics such as download and upload rates, total downloaded and uploaded
		bytes, and tracker information.`,
		RunE: RunRoot,
		// main reports the error and picks the exit code, so we don't want cobra printing it again, nor dumping usage for what is almost
		// always a runtime failure rather than a mistake at the command line
		SilenceErrors: true,
		SilenceUsage:  true,
	}

	rootConfig = &config.Config{}
)

// Execute executes the root command.
func Execute() error {
	return rootCmd.Execute()
}

//nolint:gochecknoinits // Cobra requires init function to setup flags
func init() {
	fs := flag.NewFlagSet("", flag.PanicOnError)
	klog.InitFlags(fs)
	rootCmd.Flags().AddGoFlagSet(fs)

	cobra.OnInitialize(initConfig)

	// Setup config file parsing
	rootCmd.Flags().StringVar(&cfgFile, "config", "", "config file (default is $HOME/.rtorrent-exporter.yaml)")
	rootCmd.Flags().BoolVar(&writeConfig, "write-config", false, "write the current configuration to the config file and exit")
	rootCmd.Flags().Bool("viper", true, "use Viper for configuration")
	_ = viper.BindPFlag("useViper", rootCmd.Flags().Lookup("viper"))

	// Setup telemetry flags
	rootCmd.Flags().StringVar(&rootConfig.Telemetry.Addr, "telemetry.addr", ":9135", "host:port for rTorrent exporter")
	_ = viper.BindPFlag("telemetry.addr", rootCmd.Flags().Lookup("telemetry.addr"))
	rootCmd.Flags().StringVar(&rootConfig.Telemetry.Password, "telemetry.password", "",
		"Password to be used for basic authentication to the metrics endpoint")
	_ = viper.BindPFlag("telemetry.password", rootCmd.Flags().Lookup("telemetry.password"))
	rootCmd.Flags().StringVar(&rootConfig.Telemetry.Path, "telemetry.path", "/metrics",
		"URL path for surfacing collected metrics")
	_ = viper.BindPFlag("telemetry.path", rootCmd.Flags().Lookup("telemetry.path"))
	rootCmd.Flags().DurationVar(&rootConfig.Telemetry.Timeout, "telemetry.timeout", 10*time.Second,
		"[optional] duration of how long to wait to receive http headers on telemetry addr")
	_ = viper.BindPFlag("telemetry.timeout", rootCmd.Flags().Lookup("telemetry.timeout"))
	rootCmd.Flags().StringVar(&rootConfig.Telemetry.Username, "telemetry.username", "",
		"Username to be used for basic authentication to the metrics endpoint")
	_ = viper.BindPFlag("telemetry.username", rootCmd.Flags().Lookup("telemetry.username"))
	rootCmd.Flags().BoolVar(&rootConfig.Telemetry.EnablePProf, "telemetry.enable-pprof", false,
		"[optional] enable pprof endpoints on rtorrent-exporter (for advanced debugging)")
	_ = viper.BindPFlag("telemetry.enable-pprof", rootCmd.Flags().Lookup("telemetry.enable-pprof"))

	// Setup rTorrent client connection flags
	rootCmd.Flags().StringVar(&rootConfig.Rtorrent.Addr, "rtorrent.addr", "", "address of rTorrent XML-RPC server")
	_ = viper.BindPFlag("rtorrent.addr", rootCmd.Flags().Lookup("rtorrent.addr"))
	rootCmd.Flags().StringVar(&rootConfig.Rtorrent.Username, "rtorrent.username", "",
		"[optional] username used for HTTP Basic authentication with rTorrent XML-RPC server")
	_ = viper.BindPFlag("rtorrent.username", rootCmd.Flags().Lookup("rtorrent.username"))
	rootCmd.Flags().StringVar(&rootConfig.Rtorrent.Password, "rtorrent.password", "",
		"[optional] password used for HTTP Basic authentication with rTorrent XML-RPC server")
	_ = viper.BindPFlag("rtorrent.password", rootCmd.Flags().Lookup("rtorrent.password"))
	rootCmd.Flags().BoolVar(&rootConfig.Rtorrent.Insecure, "rtorrent.insecure", false,
		"[optional] allow using XML-RPC with a non-CA signed certificate (default: false)")
	_ = viper.BindPFlag("rtorrent.insecure", rootCmd.Flags().Lookup("rtorrent.insecure"))
	rootCmd.Flags().DurationVar(&rootConfig.Rtorrent.Timeout, "rtorrent.timeout", 10*time.Second,
		"[optional] duration of how long to wait before timing out rtorrent request, including time queued behind other requests")
	_ = viper.BindPFlag("rtorrent.timeout", rootCmd.Flags().Lookup("rtorrent.timeout"))

	// Setup rTorrent exporter collection flags
	rootCmd.Flags().BoolVar(&rootConfig.Rtorrent.Downloads.Collect.Details, "rtorrent.downloads.collect.details", true,
		"[optional] collect rate and total bytes for each torrent (greatly increases metric cardinality)")
	_ = viper.BindPFlag("rtorrent.downloads.collect.details", rootCmd.Flags().Lookup("rtorrent.downloads.collect.details"))
	rootCmd.Flags().BoolVar(&rootConfig.Rtorrent.Downloads.Collect.Messages, "rtorrent.downloads.collect.messages", true,
		"[optional] collect messages for each torrent (greatly increases metric cardinality)")
	_ = viper.BindPFlag("rtorrent.downloads.collect.messages", rootCmd.Flags().Lookup("rtorrent.downloads.collect.messages"))

	// Setup rtorrent tracker collection flags
	rootCmd.Flags().BoolVar(&rootConfig.Rtorrent.Trackers.Enabled, "rtorrent.trackers.enabled", true,
		"[optional] enable tracking of tracker information (increases metric cardinality and load on rTorrent server)")
	_ = viper.BindPFlag("rtorrent.trackers.enabled", rootCmd.Flags().Lookup("rtorrent.trackers.enabled"))
	rootCmd.Flags().DurationVar(&rootConfig.Rtorrent.Trackers.Cache.MinAge, "rtorrent.trackers.cache.min-age", 10*time.Minute,
		"[optional] minimum age of a cached tracker before it is considered for refresh")
	_ = viper.BindPFlag("rtorrent.trackers.cache.min-age", rootCmd.Flags().Lookup("rtorrent.trackers.cache.min-age"))
	rootCmd.Flags().DurationVar(&rootConfig.Rtorrent.Trackers.Cache.MaxAge, "rtorrent.trackers.cache.max-age", 1*time.Hour,
		"[optional] maximum age of a cached tracker before it is considered stale")
	_ = viper.BindPFlag("rtorrent.trackers.cache.max-age", rootCmd.Flags().Lookup("rtorrent.trackers.cache.max-age"))
	rootCmd.Flags().IntVar(&rootConfig.Rtorrent.Trackers.Cache.MaxParallelRequests, "rtorrent.trackers.cache.max-parallel-requests", 5,
		"[optional] maximum number of parallel requests that will be made to rtorrent at a time for fetching tracker information")
	_ = viper.BindPFlag("rtorrent.trackers.cache.max-parallel-requests",
		rootCmd.Flags().Lookup("rtorrent.trackers.cache.max-parallel-requests"))

	rootCmd.AddCommand(versionCmd)
}

func initConfig() {
	if cfgFile != "" {
		// Use config file from the flag.
		viper.SetConfigFile(cfgFile)
	} else {
		// Find home directory.
		home, err := os.UserHomeDir()
		cobra.CheckErr(err)

		// Search config in home directory with name ".cobra" (without extension).
		viper.AddConfigPath(home)
		viper.AddConfigPath(".")
		viper.SetConfigType("yaml")
		viper.SetConfigName(".rtorrent-exporter")
	}

	configureViperEnv(viper.GetViper())

	if err := viper.ReadInConfig(); err == nil {
		klog.Infof("Using config file: %v", viper.ConfigFileUsed())
	}
	if err := loadConfig(viper.GetViper(), rootConfig); err != nil {
		klog.Fatalf("failed to unmarshal configuration: %v", err)
	}
}

// loadConfig fills cfg from viper when the viper switch is on, the flags have already been bound directly otherwise
func loadConfig(v *viper.Viper, cfg *config.Config) error {
	if !v.GetBool("useviper") {
		return nil
	}
	klog.Infof("using viper for configuration")
	return v.Unmarshal(cfg)
}

// configureViperEnv maps config keys like rtorrent.trackers.cache.min-age to RTORRENT_EXPORTER_RTORRENT_TRACKERS_CACHE_MIN_AGE
func configureViperEnv(v *viper.Viper) {
	v.SetEnvPrefix("rtorrent_exporter")
	v.SetEnvKeyReplacer(strings.NewReplacer(".", "_", "-", "_"))
	v.AutomaticEnv()
}

func RunRoot(cmd *cobra.Command, args []string) error {
	// Validate arguments passed
	klog.V(1).Info("validating flags")
	if err := validateFlags(); err != nil {
		return err
	}

	// Enable pprof for advanced debugging early if requested
	if rootConfig.Telemetry.EnablePProf {
		startPProfServer()
	}

	if writeConfig {
		klog.Info("writing configuration to file")
		if err := viper.SafeWriteConfig(); err != nil {
			return fmt.Errorf("failed to write configuration to file: %w", err)
		}
		klog.Infof("configuration written to file: %s", viper.ConfigFileUsed())
		return nil
	}

	// Setup context and wait group for graceful shutdown, the context cancels itself on SIGINT or SIGTERM
	primaryCtx, masterCancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	primaryWG := &sync.WaitGroup{}
	// Registered before the cancel so that it runs after it, which is what lets an early error return stop the children and then wait on
	// them rather than abandoning them mid-flight
	defer primaryWG.Wait()
	defer masterCancel()

	// Setup rtorrent client
	klog.V(1).Info("creating rTorrent client")
	c, err := newRtorrentClient(rootConfig)
	if err != nil {
		return fmt.Errorf("cannot create rTorrent client: %w", err)
	}

	// If tracker collection is enabled, then setup the tracker cacher and run it
	var cacher *tracker.Cacher
	if rootConfig.Rtorrent.Trackers.Enabled {
		klog.Info("tracker tracking enabled, setting up tracker cacher")
		ts := &rtorrent.TrackerService{C: c}
		cacher = tracker.NewCacher(ts, tracker.CacheOpts{
			MaxAge:                   rootConfig.Rtorrent.Trackers.Cache.MaxAge,
			MinAge:                   rootConfig.Rtorrent.Trackers.Cache.MinAge,
			MaxParallelRequests:      rootConfig.Rtorrent.Trackers.Cache.MaxParallelRequests,
			TrackerNameSubstitutions: rootConfig.Rtorrent.Trackers.TrackerNameSubstitutions,
		})

		klog.Info("starting tracker cacher")
		primaryWG.Go(func() {
			cacher.Run(primaryCtx)
		})
	}

	// Setup download collector & pre-warm any caches that may exist
	klog.Info("setting up rTorrent exporter metrics")
	colOpts := rtorrentexporter.CollectorOpts{
		DownloadDetails:    rootConfig.Rtorrent.Downloads.Collect.Details,
		DownloadMessages:   rootConfig.Rtorrent.Downloads.Collect.Messages,
		CollectTrackerInfo: rootConfig.Rtorrent.Trackers.Enabled,
		TC:                 cacher,
	}
	rte := rtorrentexporter.New(c, colOpts)
	klog.Info("pre-warming any caches for rTorrent exporter that may exist")
	if err := preWarmCaches(primaryCtx, c, rte.PreWarmCaches); err != nil {
		if primaryCtx.Err() != nil {
			klog.Infof("asked to stop while pre-warming caches, shutting down: %v", err)
			return nil
		}
		return fmt.Errorf("failed to pre-warm caches successfully: %w", err)
	}
	klog.Info("pre-warming caches for rTorrent exporter complete")
	// Registered before the listener exists, so the very first scrape already sees rtorrent metrics
	prometheus.MustRegister(rte)
	klog.Info("rTorrent exporter metrics setup complete")

	// Setup HTTP server for metrics and run it
	mhOpts := http.MetricHandlerOpts{
		MetricsAddr:    rootConfig.Telemetry.Addr,
		MetricsPass:    rootConfig.Telemetry.Password,
		MetricsPath:    rootConfig.Telemetry.Path,
		MetricsTimeout: rootConfig.Telemetry.Timeout,
		MetricsUser:    rootConfig.Telemetry.Username,
		Gatherer:       prometheus.DefaultGatherer,
	}
	mh := http.NewMetricHandler(mhOpts)
	klog.Info("starting HTTP server for metrics")
	// Written by the goroutine below and only read after primaryWG.Wait(), which is what makes that read safe
	var metricsErr error
	primaryWG.Go(func() {
		if err := mh.Run(primaryCtx); err != nil {
			metricsErr = err
			// An exporter that can't serve metrics has nothing useful left to do, so take the rest of the process down with it
			masterCancel()
		}
	})

	klog.Info(startupSummary(rootConfig))
	klog.Info("rTorrent exporter started successfully")

	waitForShutdown(primaryCtx, masterCancel)
	klog.Info("shutting down rTorrent exporter")
	primaryWG.Wait()
	if metricsErr != nil {
		return metricsErr
	}

	klog.Info("rTorrent exporter shutdown successfully")
	return nil
}

// newRtorrentClient sets up a client that talks XML-RPC to rTorrent over HTTP
func newRtorrentClient(cfg *config.Config) (rtorrent.Client, error) {
	rt := http.NewRoundTripper(http.ClientOpts{
		DialTimeout: cfg.Rtorrent.Timeout,
		Insecure:    cfg.Rtorrent.Insecure,
		Password:    cfg.Rtorrent.Password,
		Username:    cfg.Rtorrent.Username,
	})
	return rtorrent.NewWithTimeout(cfg.Rtorrent.Addr, rt, cfg.Rtorrent.Timeout)
}

// preWarmCaches closes c if ctx is cancelled while warm is running, because warm can't be interrupted any other way. After that we leave c
// open so that scrapes which are still in flight at shutdown get to finish.
func preWarmCaches(ctx context.Context, c io.Closer, warm func() error) error {
	stop := context.AfterFunc(ctx, func() { _ = c.Close() })
	defer stop()
	return warm()
}

// startupSummary is the one line we log with the effective configuration
func startupSummary(cfg *config.Config) string {
	authEnabled := cfg.Rtorrent.Username != "" && cfg.Rtorrent.Password != ""
	return fmt.Sprintf("starting rTorrent exporter on %q for server %q (telemetry timeout: %v) "+
		"(authentication: %v) (insecure: %v) (timeout: %v) (collect download details: %v) (collect messages: %v) "+
		"(collect tracker info: %v) (tracker cache min age: %v) (tracker cache max age: %v) (tracker cache max parallel requests: %v)",
		cfg.Telemetry.Addr+cfg.Telemetry.Path, cfg.Rtorrent.Addr, cfg.Telemetry.Timeout,
		authEnabled, cfg.Rtorrent.Insecure, cfg.Rtorrent.Timeout, cfg.Rtorrent.Downloads.Collect.Details,
		cfg.Rtorrent.Downloads.Collect.Messages, cfg.Rtorrent.Trackers.Enabled, cfg.Rtorrent.Trackers.Cache.MinAge,
		cfg.Rtorrent.Trackers.Cache.MaxAge, cfg.Rtorrent.Trackers.Cache.MaxParallelRequests,
	)
}

// waitForShutdown blocks until ctx is done, which is either SIGINT / SIGTERM or a fatal error in one of the children.
func waitForShutdown(ctx context.Context, stop context.CancelFunc) {
	<-ctx.Done()
	// Restore default signal handling so that a second SIGINT during a slow drain kills us instead of being swallowed
	stop()
}

// startPProfServer serves the pprof handlers on a mux of its own, so that we're not also exposing whatever else happens to have found its
// way onto DefaultServeMux. It never returns an error to the caller, because failing to start a debugging aid shouldn't stop the exporter.
func startPProfServer() {
	mux := nethttp.NewServeMux()
	mux.HandleFunc("/debug/pprof/", pprof.Index)
	mux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
	mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
	mux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
	mux.HandleFunc("/debug/pprof/trace", pprof.Trace)

	server := &nethttp.Server{
		Addr:              pprofAddr,
		Handler:           mux,
		ReadHeaderTimeout: pprofReadHeaderTimeout,
	}

	go func() {
		klog.Infof("starting pprof server on %q", pprofAddr)
		klog.Info(server.ListenAndServe())
	}()
}

func validateFlags() error {
	return validateConfig(rootConfig)
}

func validateConfig(cfg *config.Config) error {
	if cfg.Rtorrent.Addr == "" {
		return errors.New("address of rTorrent XML-RPC server must be specified with '--rtorrent.addr' flag")
	}
	if cfg.Rtorrent.Timeout <= 0 {
		return errors.New("timeout for rTorrent request must be greater than 0")
	}
	if cfg.Telemetry.Timeout <= 0 {
		return errors.New("timeout for telemetry request must be greater than 0")
	}
	// The metrics path ends up in a ServeMux method pattern, which panics at registration time on a malformed path, so we reject it here
	// with a proper error instead
	if !strings.HasPrefix(cfg.Telemetry.Path, "/") {
		return errors.New("telemetry path must begin with '/', please check the '--telemetry.path' flag")
	}
	if strings.ContainsAny(cfg.Telemetry.Path, " \t{}") {
		return errors.New("telemetry path must not contain whitespace or braces, please check the '--telemetry.path' flag")
	}

	// Validate telemetry settings
	telemetryUserSet := cfg.Telemetry.Username != ""
	telemetryPassSet := cfg.Telemetry.Password != ""
	if telemetryUserSet != telemetryPassSet {
		return errors.New("telemetry basic authentication requires both '--telemetry.username' and '--telemetry.password' to be set " +
			"(or neither)")
	}

	// Validate tracker settings
	rtorrentUserSet := cfg.Rtorrent.Username != ""
	rtorrentPassSet := cfg.Rtorrent.Password != ""
	if rtorrentUserSet != rtorrentPassSet {
		return errors.New("rTorrent basic authentication requires both '--rtorrent.username' and '--rtorrent.password' to be set " +
			"(or neither)")
	}

	if cfg.Rtorrent.Trackers.Enabled && !cfg.Rtorrent.Downloads.Collect.Details {
		return errors.New("collecting tracker information requires collecting download details, please either disable " +
			"rtorrent.trackers.enabled or enable rtorrent.downloads.collect.details")
	}
	if !cfg.Rtorrent.Trackers.Enabled {
		return nil
	}

	if cfg.Rtorrent.Trackers.Cache.MinAge <= 0 {
		return errors.New("minimum age of a cached tracker must be greater than 0")
	}
	if cfg.Rtorrent.Trackers.Cache.MaxAge <= 0 {
		return errors.New("maximum age of a cached tracker must be greater than 0")
	}
	// The refresh jitter is drawn from the window between the two, so there has to be one
	if cfg.Rtorrent.Trackers.Cache.MinAge >= cfg.Rtorrent.Trackers.Cache.MaxAge {
		return errors.New("minimum age of a cached tracker must be less than the maximum age")
	}
	if cfg.Rtorrent.Trackers.Cache.MaxParallelRequests <= 0 {
		return errors.New("maximum number of parallel requests that will be made to rtorrent at a time for fetching tracker " +
			"information must be greater than 0")
	}

	// Attempt to compile all regex matchers
	for i := range cfg.Rtorrent.Trackers.TrackerNameSubstitutions {
		tns := &cfg.Rtorrent.Trackers.TrackerNameSubstitutions[i]
		if tns.ConvertTo == "" {
			return fmt.Errorf("tracker name substitution %v must have a 'convert-to' value", i)
		}
		for _, m := range tns.Matchers {
			r, err := regexp.Compile(m)
			if err != nil {
				return fmt.Errorf("failed to compile regexp for tracker (%s) name substitution %v (index %d): %w",
					tns.ConvertTo, m, i, err)
			}
			tns.CompiledMatchers = append(tns.CompiledMatchers, r)
		}
	}

	return nil
}
