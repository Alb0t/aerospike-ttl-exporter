package main

import (
	"context"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	as "github.com/aerospike/aerospike-client-go/v8"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	log "github.com/sirupsen/logrus"
)

var supportsPKI = flag.Bool("supports-pki", false, "Report PKI support and exit without loading configuration")

func main() {
	flag.Parse()
	if *supportsPKI {
		fmt.Println("pki")
		return
	}
	var cfg conf
	if err := cfg.setConf(); err != nil {
		log.Fatal(err)
	}
	log.SetFormatter(&log.TextFormatter{FullTimestamp: true})
	log.SetOutput(os.Stdout)
	if cfg.Service.Verbose {
		log.SetLevel(log.DebugLevel)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, cfg); err != nil {
		log.Fatal(err)
	}
	log.Info("Shutdown complete")
}

func run(ctx context.Context, cfg conf) error {
	s := cfg.Service
	const maxSeconds = int64((1<<63 - 1) / time.Second)
	valid := func(seconds int) bool { return seconds > 0 && int64(seconds) <= maxSeconds }
	if !valid(s.FrequencySecs) || (s.AutoDiscover && !valid(s.DiscoveryIntervalSecs)) {
		return fmt.Errorf("scheduler intervals must be positive and fit in a time.Duration")
	}
	policy, seed, err := s.connectionPolicy()
	if err != nil {
		return fmt.Errorf("configure Aerospike: %w", err)
	}
	var ips map[string]bool
	if !s.SkipNodeCheck {
		ips, err = localAddresses()
		if err != nil {
			return err
		}
	}
	client, connErr := as.NewClientWithPolicyAndHost(policy, seed)
	if connErr != nil {
		return fmt.Errorf("connect to Aerospike: %w", connErr)
	}
	registerCoreMetrics()
	e := &exporter{config: cfg, client: client, localIPs: ips, registry: newHistRegistry(prometheus.DefaultRegisterer)}
	if !s.AutoDiscover {
		sets := make([]effectiveSet, 0, len(cfg.Monitor))
		for _, override := range cfg.Monitor {
			sets = append(sets, staticSet(override))
		}
		e.registry.reconcile(sets)
	}
	mux := http.NewServeMux()
	mux.Handle("/metrics", promhttp.Handler())
	srv := &http.Server{Addr: s.ListenPort, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	listenerErr := make(chan error, 1)
	go func() { listenerErr <- srv.ListenAndServe() }()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stopped := make(chan struct{})
	go func() {
		e.collect(ctx)
		client.Close()
		close(stopped)
	}()
	select {
	case <-ctx.Done():
	case err = <-listenerErr:
	}
	cancel()
	// Some SDK operations only support timeouts. Bound the overall grace period
	// if an in-flight call cannot finish before termination.
	grace, done := context.WithTimeout(context.Background(), 5*time.Second)
	defer done()
	if shutdownErr := srv.Shutdown(grace); shutdownErr != nil {
		return shutdownErr
	}
	select {
	case <-stopped:
		return err
	case <-grace.Done():
		return fmt.Errorf("stop exporter: %w", grace.Err())
	}
}

func (e *exporter) collect(ctx context.Context) {
	s := e.config.Service
	var wg sync.WaitGroup
	if s.AutoDiscover {
		e.runDiscovery(ctx)
		wg.Go(func() { periodic(ctx, time.Duration(s.DiscoveryIntervalSecs)*time.Second, e.runDiscovery) })
	}
	e.scan(ctx)
	periodic(ctx, time.Duration(s.FrequencySecs)*time.Second, e.scan)
	wg.Wait()
}

// Run callbacks serially so slow passes cannot overlap.
func periodic(ctx context.Context, interval time.Duration, job func(context.Context)) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if ctx.Err() == nil {
				job(ctx)
			}
		}
	}
}
