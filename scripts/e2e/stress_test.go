//go:build e2e

package e2e

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	as "github.com/aerospike/aerospike-client-go/v8"
)

func seedLoad(t *testing.T, set string, count int) {
	t.Helper()
	if os.Getenv("TTL_STRESS") != "1" {
		t.Skip("requires just stress")
	}
	c := connect(t)
	const workers = 8
	var wg sync.WaitGroup
	for id := range workers {
		wg.Go(func() {
			for i := id; i < count; i += workers {
				key, err := as.NewKey("test", set, i)
				if err != nil {
					t.Error(err)
					return
				}
				if err := c.Put(as.NewWritePolicy(0, uint32(900+i%600)), key, as.BinMap{"v": strings.Repeat("x", 1+i%256)}); err != nil {
					t.Error(err)
					return
				}
			}
		})
	}
	wg.Wait()
	if t.Failed() {
		t.FailNow()
	}
}

func loadConfig(t *testing.T, set string, extra string) string {
	path := t.TempDir() + "/load.yaml"
	cfg := fmt.Sprintf(`service:
  frequencySecs: 1
  verbose: %t
monitor:
  - namespace: test
    set: %s
    ttlBuckets: {mode: static, static: [600s, 1200s, 1800s]}
    quantileTargets: [0.5, 0.99]
    sizeHistogramEnabled: true
    sizeBuckets: {mode: static, static: [128, 256, 512]}
    ttlBytesHistogramEnabled: true
%s
`, set == "pressure", set, extra)
	check(t, os.WriteFile(path, []byte(cfg), 0600))
	return path
}

func TestLoad(t *testing.T) {
	const count = 100000
	seedLoad(t, "load", count)
	started := time.Now()
	pid, _, stop := launch(t, loadConfig(t, "load", ""))
	s := series{"test", "load"}
	updated := s.key("scan_last_updated")
	await(t, "first observations", func(m snapshot) bool { return m[s.key("size_bytes_hist_count")] > 0 })
	var last float64
	var timings []time.Duration
	for completed := 0; completed < 3; {
		// Issue four simultaneous HTTP requests. Only compare refresh times
		// across batches, since concurrent responses can finish out of order.
		type response struct {
			m       snapshot
			err     error
			elapsed time.Duration
		}
		var batch [4]response
		var wg sync.WaitGroup
		for i := range batch {
			wg.Go(func() {
				begin := time.Now()
				m, err := scrape()
				batch[i] = response{m, err, time.Since(begin)}
			})
		}
		wg.Wait()
		for _, r := range batch {
			check(t, r.err)
			timings = append(timings, r.elapsed)
		}
		m := batch[0].m
		if m[updated] > last {
			last = m[updated]
			completed++
			m.expect(t, s.key("size_bytes_quantiles_count"), count)
			for _, dim := range []string{"expiry_count", "expiry_bytes"} {
				m.expect(t, s.key(dim+"_quantiles_count", "ttlUnit", "seconds"), count)
			}
		}
		if time.Since(started) > 4*time.Minute {
			t.Fatal("fewer than three completed scans")
		}
		time.Sleep(50 * time.Millisecond)
	}
	duration := time.Since(started)
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	check(t, err)
	var kib int
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "VmHWM:") {
			_, err := fmt.Sscanf(line, "VmHWM: %d kB", &kib)
			check(t, err)
		}
	}
	stop(syscall.SIGTERM)
	slices.Sort(timings)
	p99 := timings[(99*len(timings)-1)/100]
	t.Logf("3 scans of %d records in %v, peak RSS %.1f MiB, %d scrapes p99 %v max %v", count, duration, float64(kib)/1024, len(timings), p99, timings[len(timings)-1])
	if kib <= 0 || kib > 128*1024 || len(timings) < 30 || p99 > 500*time.Millisecond {
		t.Fatal("load budget exceeded or insufficient samples")
	}
}

func TestPressure(t *testing.T) {
	seedLoad(t, "pressure", 2000)
	s := series{"test", "pressure"}
	const paused = "/tmp/pause-pressure.paused"
	for _, name := range []string{"shutdown", "metadata"} {
		t.Run(name, func(t *testing.T) {
			check(t, os.WriteFile("/tmp/pause-pressure", nil, 0600))
			t.Cleanup(func() { os.Remove(paused) })
			_, log, stop := launch(t, loadConfig(t, "pressure", `    reportCount: 10
    policyTotalTimeout: 700ms
    policySocketTimeout: 20s
    scanTotalTimeout: 30s
    scanSocketTimeout: 30s`))
			await(t, "full queue", func(m snapshot) bool { _, err := os.Stat(paused); return err == nil })
			if name == "shutdown" {
				stop(syscall.SIGTERM)
				return
			}
			check(t, os.WriteFile("/tmp/stall", nil, 0600))
			start := time.Now()
			m := await(t, "metadata timeout", func(m snapshot) bool {
				data, err := os.ReadFile(log)
				check(t, err)
				return m[s.key("scan_time_seconds")] > 0 && strings.Contains(string(data), "TIMEOUT")
			})
			elapsed := time.Since(start)
			check(t, os.WriteFile("/tmp/resume", nil, 0600))
			m.absent(t, s, "scan_last_updated", "quantile_last_refresh", "expiry_count_quantiles")
			if elapsed < 450*time.Millisecond || elapsed > 4*time.Second {
				t.Fatalf("expected metadata timeout, elapsed %v", elapsed)
			}
			await(t, "successful scan after timeout", func(m snapshot) bool { return m[s.key("scan_last_updated")] > 0 })
			stop(syscall.SIGTERM)
		})
	}
}
