//go:build e2e

package e2e

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	as "github.com/aerospike/aerospike-client-go/v8"
	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
)

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func connect(t *testing.T) *as.Client {
	t.Helper()
	deadline := time.Now().Add(35 * time.Second)
	for {
		c, err := as.NewClient("127.0.0.1", 3000)
		if err == nil {
			t.Cleanup(c.Close)
			return c
		}
		if time.Now().After(deadline) {
			t.Fatal(err)
		}
		time.Sleep(300 * time.Millisecond)
	}
}

// Ask the server for actual storage bytes, including version-dependent overhead.
func put(t *testing.T, c *as.Client, ns, set, key string, ttl uint32, length int) float64 {
	t.Helper()
	k, err := as.NewKey(ns, set, key)
	check(t, err)
	check(t, c.Put(as.NewWritePolicy(0, ttl), k, as.BinMap{"v": strings.Repeat("x", length)}))
	w := as.NewWritePolicy(0, as.TTLDontUpdate)
	w.ReadTouchTTLPercent = -1
	r, err := c.Operate(w, k, as.ExpReadOp("bytes", as.ExpRecordSize(), as.ExpReadFlagDefault))
	check(t, err)
	return float64(r.Bins["bytes"].(int))
}

func start(t *testing.T, config string) func(syscall.Signal) {
	t.Helper()
	_, _, stop := launch(t, config)
	return stop
}

func launch(t *testing.T, config string) (int, string, func(syscall.Signal)) {
	t.Helper()
	log, err := os.CreateTemp(t.TempDir(), "exporter")
	check(t, err)
	cmd := exec.Command("/tmp/exporter", "-configFile", config)
	cmd.Stdout, cmd.Stderr = log, log
	check(t, cmd.Start())
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	t.Cleanup(func() {
		cmd.Process.Kill()
		log.Close()
		if t.Failed() {
			data, _ := os.ReadFile(log.Name())
			t.Log(string(data))
		}
	})
	return cmd.Process.Pid, log.Name(), func(sig syscall.Signal) {
		t.Helper()
		check(t, cmd.Process.Signal(sig))
		select {
		case err := <-done:
			check(t, err)
		case <-time.After(8 * time.Second):
			t.Fatal("shutdown timed out")
		}
		data, err := os.ReadFile(log.Name())
		check(t, err)
		if !strings.Contains(string(data), "Shutdown complete") {
			t.Fatal("missing clean shutdown")
		}
	}
}

type snapshot map[string]float64

var httpClient = http.Client{Timeout: 2 * time.Second}

func scrape() (snapshot, error) {
	resp, err := httpClient.Get("http://127.0.0.1:9634/metrics")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("metrics: %s", resp.Status)
	}
	d := expfmt.SampleDecoder{Dec: expfmt.NewDecoder(resp.Body, expfmt.ResponseFormat(resp.Header)), Opts: &expfmt.DecodeOptions{}}
	m := snapshot{}
	for {
		var v model.Vector
		err := d.Decode(&v)
		if err == io.EOF {
			return m, nil
		}
		if err != nil {
			return nil, err
		}
		for _, s := range v {
			if strings.HasPrefix(string(s.Metric[model.MetricNameLabel]), "aerospike_ttl_") {
				m[s.Metric.String()] = float64(s.Value)
			}
		}
	}
}

func await(t *testing.T, description string, ready func(snapshot) bool) snapshot {
	t.Helper()
	deadline := time.Now().Add(40 * time.Second)
	for {
		m, err := scrape()
		if err == nil && ready(m) {
			return m
		}
		if time.Now().After(deadline) {
			t.Fatalf("waiting for %s: %v, samples %v", description, err, m)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

type series struct{ ns, set string }

func (s series) key(name string, extra ...string) string {
	labels := model.Metric{model.MetricNameLabel: model.LabelValue("aerospike_ttl_" + name), "namespace": model.LabelValue(s.ns)}
	if s.set != "" {
		labels["set"] = model.LabelValue(s.set)
	}
	for i := 0; i < len(extra); i += 2 {
		labels[model.LabelName(extra[i])] = model.LabelValue(extra[i+1])
	}
	return labels.String()
}
func (m snapshot) expect(t *testing.T, key string, want float64) {
	t.Helper()
	if got, ok := m[key]; !ok || got != want {
		t.Errorf("%s = %v (present=%t), want %v", key, got, ok, want)
	}
}
func (m snapshot) absent(t *testing.T, s series, prefixes ...string) {
	t.Helper()
	for k := range m {
		if !strings.Contains(k, fmt.Sprintf("namespace=%q", s.ns)) || !strings.Contains(k, fmt.Sprintf("set=%q", s.set)) {
			continue
		}
		for _, prefix := range prefixes {
			if strings.HasPrefix(k, "aerospike_ttl_"+prefix) {
				t.Errorf("unexpected series %s", k)
			}
		}
	}
}

// Add more than the SDK's 50-record queue can buffer. Block the consumer
// after ten records so discovery or an outage overlaps a real partial scan.
func pauseScan(t *testing.T, c *as.Client, s series) ([]*as.Key, snapshot, func()) {
	t.Helper()
	set := s.set
	if set == "NULLSET" {
		set = ""
	}
	var keys []*as.Key
	for i := 0; i < 150; i++ {
		key, err := as.NewKey(s.ns, set, i)
		check(t, err)
		check(t, c.Put(as.NewWritePolicy(0, 3600), key, as.BinMap{"v": strings.Repeat("w", 512)}))
		keys = append(keys, key)
	}
	path := "/tmp/pause-" + s.set
	check(t, os.WriteFile(path, nil, 0600))
	m := await(t, "partial scan of "+s.set, func(m snapshot) bool { _, err := os.Stat(path + ".paused"); return err == nil })
	return keys, m, func() { check(t, os.Remove(path+".paused")) }
}

func TestExporter(t *testing.T) {
	if os.Getenv("TTL_E2E_DISPOSABLE") != "1" {
		t.Skip("run just e2e to create a disposable database")
	}
	c := connect(t)
	mixed := series{"test", "mixed"}
	other := series{"other", "mixed"}
	late := series{"test", "late"}
	seeded := time.Now()
	small := put(t, c, "test", "mixed", "short", 1200, 8)
	large := put(t, c, "test", "mixed", "long", 3600, 2048)
	medium := put(t, c, "test", "mixed", "forever", as.TTLDontExpire, 512)
	put(t, c, "other", "mixed", "only", 7200, 16)
	t.Run("static", func(t *testing.T) {
		// A read touch can extend TTL without changing the record generation.
		// Age the record so even a one-second TTL clock can distinguish a reset.
		k, err := as.NewKey("test", "mixed", "short")
		check(t, err)
		readTTL := func() uint32 {
			p := as.NewPolicy()
			p.ReadTouchTTLPercent = -1
			r, err := c.GetHeader(p, k)
			check(t, err)
			return r.Expiration
		}
		time.Sleep(3 * time.Second)
		before := readTTL()
		stop := start(t, "static.yaml")
		m := await(t, "first complete scan", func(m snapshot) bool { return m[mixed.key("scan_last_updated")] > 0 })
		m.absent(t, other, "")
		// The first completed scan must count each record exactly once.
		for _, h := range []struct {
			name   string
			bounds []string
			counts []float64
		}{
			{"expiry_count_hist", []string{"600", "1800", "5400"}, []float64{0, 1, 2}},
			{"expiry_bytes_hist", []string{"600", "1800", "5400"}, []float64{0, small, small + large}},
			{"size_bytes_hist", []string{"256", "1024"}, []float64{1, 2}},
		} {
			var labels []string
			if strings.HasPrefix(h.name, "expiry") {
				labels = []string{"ttlUnit", "seconds"}
			}
			for i, b := range h.bounds {
				m.expect(t, mixed.key(h.name+"_bucket", append(labels, "le", b)...), h.counts[i])
			}
		}
		m.expect(t, mixed.key("size_bytes_hist_count"), 3)
		m.expect(t, mixed.key("size_bytes_hist_sum"), small+medium+large)
		m.expect(t, mixed.key("expiry_count_hist_count", "ttlUnit", "seconds"), 2)
		m.expect(t, mixed.key("expiry_bytes_hist_count", "ttlUnit", "seconds"), small+large)
		m.expect(t, mixed.key("size_bytes_quantiles", "quantile", "0.5"), medium)
		min, max := m[mixed.key("min_ttl_seconds")], m[mixed.key("max_ttl_seconds")]
		elapsed := time.Since(seeded).Seconds() + 2
		if min < 1200-elapsed || min > 1201 || max < 3600-elapsed || max > 3601 {
			t.Errorf("unexpected TTL range %v..%v", min, max)
		}
		m.expect(t, mixed.key("expiry_count_quantiles", "ttlUnit", "seconds", "quantile", "0.5"), (min+max)/2)
		m.expect(t, mixed.key("expiry_bytes_quantiles", "ttlUnit", "seconds", "quantile", "0.5"), max)
		for _, name := range []string{"scan_last_updated", "quantile_last_refresh_success_ts"} {
			if m[mixed.key(name)] < float64(seeded.Unix()) {
				t.Errorf("stale %s", name)
			}
		}
		stop(syscall.SIGINT)
		after := readTTL()
		if after > before {
			t.Errorf("exporter extended TTL from %d to %d", before, after)
		}
		// Negative control: repeat the same metadata operation with server defaults.
		_, err = c.Operate(as.NewWritePolicy(0, as.TTLDontUpdate), k, as.ExpReadOp("bytes", as.ExpRecordSize(), as.ExpReadFlagDefault))
		check(t, err)
		if touched := readTTL(); touched <= after {
			t.Fatalf("read-touch control failed: TTL %d -> %d", after, touched)
		}
	})
	if t.Failed() {
		return
	}
	// Start immediately after creating a new set, before assuming that nsup
	// has published its TTL histogram. Leave the default 3h discovery interval.
	named := series{"test", "~NULLSET"}
	put(t, c, "test", "NULLSET", "one", 900, 32)
	put(t, c, "test", "NULLSET", "two", 900, 32)
	cold := t.TempDir() + "/cold.yaml"
	check(t, os.WriteFile(cold, []byte("service: {autoDiscover: true}\n"), 0600))
	stopCold := start(t, cold)
	initial := await(t, "first auto-fit scan", func(m snapshot) bool { return m[named.key("scan_last_updated")] > 0 })
	initial.expect(t, named.key("size_bytes_quantiles_count"), 2)
	// Every fitted bound must carry seconds and agree with the actual
	// scanned TTLs, independently of the server's histogram resolution.
	lo, hi := initial[mixed.key("min_ttl_seconds")], initial[mixed.key("max_ttl_seconds")]
	edges := 0
	for key, count := range initial {
		if !strings.HasPrefix(key, "aerospike_ttl_expiry_count_hist_bucket{") {
			continue
		}
		_, rest, ok := strings.Cut(key, `le="`)
		if !ok {
			continue
		}
		le, _, _ := strings.Cut(rest, `"`)
		if le == "+Inf" || key != mixed.key("expiry_count_hist_bucket", "ttlUnit", "seconds", "le", le) {
			continue
		}
		bound, err := strconv.ParseFloat(le, 64)
		check(t, err)
		want := 0.0
		if bound >= lo {
			want++
		}
		if bound >= hi {
			want++
		}
		if count != want {
			t.Errorf("auto bucket %s = %v, want %v", key, count, want)
		}
		edges++
	}
	if edges != 11 || lo < 1100 || hi < 3500 {
		t.Fatalf("unexpected auto-fit bounds: %d edges, TTL range %v..%v", edges, lo, hi)
	}
	stopCold(syscall.SIGTERM)
	stop := start(t, "discovery.yaml")
	m := await(t, "both namespaces", func(m snapshot) bool {
		return m[mixed.key("scan_last_updated")] > 0 && m[other.key("scan_last_updated")] > 0
	})
	m.expect(t, series{"test", ""}.key("default_ttl_seconds"), 0)
	m.expect(t, series{"other", ""}.key("default_ttl_seconds"), 3600)
	m.expect(t, mixed.key("size_bytes_quantiles_count"), 3)
	m.expect(t, mixed.key("expiry_count_quantiles_count", "ttlUnit", "seconds"), 2)
	m.expect(t, other.key("expiry_count_hist_bucket", "ttlUnit", "hours", "le", "1"), 0)
	if m[other.key("expiry_count_hist_bucket", "ttlUnit", "hours", "le", "3")] < 1 {
		t.Error("missing hourly override")
	}
	m.absent(t, other, "size_bytes_", "expiry_bytes_", "expiry_count_quantiles", "quantile_last_refresh")
	m.absent(t, late, "")
	// A successful permanent-only scan clears both extrema. The outage
	// check below separately ensures a failed scan leaves them intact.
	put(t, c, "other", "mixed", "only", as.TTLDontExpire, 16)
	m = await(t, "cleared TTL range", func(m snapshot) bool {
		_, present := m[other.key("min_ttl_seconds")]
		return !present && m[other.key("scan_last_updated")] > 0
	})
	m.absent(t, other, "min_ttl_seconds", "max_ttl_seconds")
	put(t, c, "other", "mixed", "only", 900, 16)
	m = await(t, "restored TTL range", func(m snapshot) bool { return m[other.key("min_ttl_seconds")] > 0 })
	m.expect(t, other.key("max_ttl_seconds"), m[other.key("min_ttl_seconds")])
	if m[other.key("min_ttl_seconds")] > 901 {
		t.Fatal("stale range after TTL restored")
	}
	// The synthetic NULLSET disappears as soon as its last record is deleted.
	// Named set metadata persists until a cold restart.
	null := series{"test", "NULLSET"}
	put(t, c, "test", "", "setless", 900, 32)
	put(t, c, "test", "late", "new", 1800, 16)
	m = await(t, "new set", func(m snapshot) bool {
		return m[late.key("scan_last_updated")] > 0 && m[null.key("scan_last_updated")] > 0
	})
	m.expect(t, late.key("size_bytes_quantiles_count"), 1)
	m.absent(t, late, "expiry_count_hist")
	m.expect(t, null.key("size_bytes_quantiles_count"), 1)
	m.expect(t, named.key("size_bytes_quantiles_count"), 2)
	m.expect(t, mixed.key("size_bytes_quantiles_count"), 3)
	keys, partial, resume := pauseScan(t, c, null)
	for _, k := range keys {
		_, err := c.Delete(nil, k)
		check(t, err)
	}
	key, keyErr := as.NewKey("test", "", "setless")
	check(t, keyErr)
	deleted, deleteErr := c.Delete(nil, key)
	check(t, deleteErr)
	if !deleted {
		t.Fatal("missing setless record")
	}
	m = await(t, "live NULLSET removal", func(m snapshot) bool { _, exists := m[null.key("scan_last_updated")]; return !exists })
	m.absent(t, null, "")
	m.expect(t, named.key("size_bytes_quantiles_count"), 2)
	m.expect(t, late.key("size_bytes_quantiles_count"), 1)

	resume()
	m = await(t, "next scan after concurrent removal", func(m snapshot) bool {
		return m[mixed.key("scan_last_updated")] > partial[mixed.key("scan_last_updated")]
	})
	m.absent(t, null, "")
	m.expect(t, named.key("size_bytes_quantiles_count"), 2)

	_, partial, resume = pauseScan(t, c, late)
	check(t, os.WriteFile("/tmp/restart", nil, 0600))
	await(t, "server outage", func(m snapshot) bool { _, err := os.Stat("/tmp/offline"); return err == nil })
	resume()
	// Keep the database offline across at least two scheduled scans.
	time.Sleep(2500 * time.Millisecond)
	m, err := scrape()
	check(t, err)
	for _, key := range []string{
		late.key("scan_last_updated"), late.key("quantile_last_refresh_success_ts"),
		late.key("size_bytes_quantiles_count"), late.key("size_bytes_quantiles", "quantile", "0.5"),
		late.key("expiry_count_quantiles", "ttlUnit", "seconds", "quantile", "0.5"),
		late.key("min_ttl_seconds"), late.key("max_ttl_seconds"),
	} {
		if _, ok := partial[key]; !ok {
			t.Fatalf("missing pre-outage sample %s", key)
		}
		m.expect(t, key, partial[key])
	}
	check(t, os.WriteFile("/tmp/reconnect", nil, 0600))
	fresh := connect(t)
	put(t, fresh, "test", "recovered", "after", 900, 8)
	recovered := series{"test", "recovered"}
	m = await(t, "new scan after restart", func(m snapshot) bool { return m[recovered.key("scan_last_updated")] > 0 })
	m.expect(t, recovered.key("size_bytes_quantiles_count"), 1)
	m.absent(t, late, "")
	m.absent(t, mixed, "")
	m.absent(t, other, "")
	stop(syscall.SIGTERM)
}

// Continuously grow or shrink named sets during cold discovery. An independent
// namespace must become scannable too, and no setless series may appear.
func TestBusyDiscovery(t *testing.T) {
	if os.Getenv("TTL_E2E_DISPOSABLE") != "1" {
		t.Skip("requires disposable server")
	}
	c := connect(t)
	put(t, c, "other", "quiet", "seed", 900, 16)
	const sets = 40
	key := func(t *testing.T, i int) *as.Key {
		k, err := as.NewKey("test", fmt.Sprintf("busy%d", i%sets), i)
		check(t, err)
		return k
	}
	for i := range sets {
		check(t, c.Put(nil, key(t, i), as.BinMap{"v": 1}))
	}
	config := t.TempDir() + "/busy.yaml"
	check(t, os.WriteFile(config, []byte(`service:
  autoDiscover: true
  frequencySecs: 1
  discoveryIntervalSecs: 1
  discoveryDefaults:
    recordCount: 1
    quantileTargets: []
    ttlBuckets: {mode: static, static: [600s, 1800s]}
`), 0600))
	for _, phase := range []string{"insert", "delete"} {
		t.Run(phase, func(t *testing.T) {
			// Keep writes going while repeatedly checking the HTTP endpoint.
			stop := start(t, config)
			defer stop(syscall.SIGTERM)
			quiet := series{"other", "quiet"}.key("scan_last_updated")
			busy := series{"test", "busy39"}.key("scan_last_updated")
			deadline := time.Now().Add(8 * time.Second)
			var first float64
			for i := sets; time.Now().Before(deadline); i++ {
				if phase == "insert" {
					check(t, c.Put(nil, key(t, i), as.BinMap{"v": 1}))
				} else {
					removed, err := c.Delete(nil, key(t, i))
					check(t, err)
					if i == sets && !removed {
						t.Fatal("no seeded record to delete")
					}
				}
				if i%100 != 0 {
					continue
				}
				m, err := scrape()
				if err != nil {
					continue
				}
				m.absent(t, series{"test", "NULLSET"}, "")
				if m[busy] > 0 && m[quiet] > 0 {
					if first > 0 && m[quiet] > first {
						return
					}
					first = m[quiet]
				}
			}
			t.Fatal("did not complete scans in both namespaces during writes")
		})
	}
}

func TestPermanentProgress(t *testing.T) {
	if os.Getenv("TTL_E2E_DISPOSABLE") != "1" {
		t.Skip("requires disposable server")
	}
	c := connect(t)
	for i := range 25 {
		put(t, c, "test", "progress", fmt.Sprint(i), as.TTLDontExpire, 8)
	}
	config := t.TempDir() + "/progress.yaml"
	check(t, os.WriteFile(config, []byte(`service: {verbose: true}
monitor:
  - namespace: test
    set: progress
    reportCount: 10
    ttlBuckets: {mode: static, static: [600s]}
`), 0600))
	_, log, stop := launch(t, config)
	s := series{"test", "progress"}
	await(t, "permanent record scan", func(m snapshot) bool { return m[s.key("scan_last_updated")] > 0 })
	stop(syscall.SIGTERM)
	data, err := os.ReadFile(log)
	check(t, err)
	lines := string(data)
	if strings.Count(lines, "Scan progress") != 2 || !strings.Contains(lines, "inspected=10") || !strings.Contains(lines, "inspected=20") {
		t.Fatal("expected progress only at inspected records 10 and 20")
	}
}
