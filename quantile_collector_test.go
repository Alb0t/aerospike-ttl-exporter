package main

import (
	"math"
	"runtime"
	"testing"
	"weak"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

func TestExactQuantile(t *testing.T) {
	data := []float64{1, 2, 3, 4, 5, 6, 7, 8, 9, 10}
	tests := []struct {
		q    float64
		want float64
	}{
		{0.50, 5.5},
		{0.90, 9.1},
		{0.99, 9.91},
		{0.0, 1.0},
		{1.0, 10.0},
	}
	for _, tt := range tests {
		got := exactQuantile(data, tt.q)
		if math.Abs(got-tt.want) > 0.01 {
			t.Errorf("exactQuantile(data, %.2f) = %.2f, want %.2f", tt.q, got, tt.want)
		}
	}
}

func TestComputeQuantilesEmpty(t *testing.T) {
	r := computeQuantiles(nil, defaultQuantileTargets)
	if r != nil {
		t.Error("expected nil for empty data")
	}
}

func TestQuantileCollectorSnapshot(t *testing.T) {
	reg := prometheus.NewRegistry()
	qc := newQuantileCollector("testns", "testset", "seconds", quantileDimTargets{ttl: defaultQuantileTargets, size: defaultQuantileTargets})
	reg.MustRegister(qc)

	// before any publish, should emit nothing
	count := testutil.CollectAndCount(qc)
	if count != 0 {
		t.Errorf("expected 0 metrics before publish, got %d", count)
	}

	// feed data and publish
	samples := qc.samples()
	for i := 1; i <= 100; i++ {
		samples.observeTTL(float64(i))
		samples.observeSize(float64(i * 10))
	}
	qc.publish(samples.compute())

	count = testutil.CollectAndCount(qc)
	if count != 2 {
		t.Errorf("expected 2 summary metrics after publish, got %d", count)
	}

	// partial data (no publish) should still serve old values
	samples = qc.samples()
	samples.observeTTL(999)
	count = testutil.CollectAndCount(qc)
	if count != 2 {
		t.Errorf("expected 2 metrics during partial scan, got %d", count)
	}
}

func TestPublishEmptyClearsLive(t *testing.T) {
	qc := newQuantileCollector("ns", "set", "seconds", quantileDimTargets{ttl: defaultQuantileTargets, size: defaultQuantileTargets})

	samples := qc.samples()
	for i := 1; i <= 50; i++ {
		samples.observeTTL(float64(i))
		samples.observeSize(float64(i * 10))
	}
	qc.publish(samples.compute())

	count := testutil.CollectAndCount(qc)
	if count != 2 {
		t.Fatalf("expected 2 metrics after first publish, got %d", count)
	}

	samples = qc.samples()
	qc.publish(samples.compute())

	count = testutil.CollectAndCount(qc)
	if count != 0 {
		t.Errorf("expected 0 metrics after empty publish, got %d", count)
	}
}

// Keep the collector alive across GC. A single reference to a backing array
// would keep its first element reachable even after the scan returned.
func TestQuantilesReleaseRawSamples(t *testing.T) {
	targets := []float64{0.5}
	q := newQuantileCollector("test", "gc", "seconds", quantileDimTargets{ttl: targets, size: targets, ttlSize: targets})
	defer runtime.KeepAlive(q)
	for _, success := range []bool{true, false} {
		samples := q.samples()
		n := 4096
		if !success {
			n = 512
		}
		for i := n; i > 0; i-- {
			samples.observeTTL(float64(i))
			samples.observeSize(float64(i * 2))
			samples.observeTTLWithSize(float64(i), float64(i*2))
		}
		ttl, size, weighted := weak.Make(&samples.ttl[0]), weak.Make(&samples.size[0]), weak.Make(&samples.ttlSize[0])
		if success {
			q.publish(samples.compute())
		}
		runtime.GC()
		if ttl.Value() != nil || size.Value() != nil || weighted.Value() != nil {
			t.Fatalf("retained raw samples after success=%v", success)
		}
		live := q.live.Load()
		if live.ttl.quantiles[0.5] != 2048.5 || live.size.quantiles[0.5] != 4097 || live.ttlSize.quantiles[0.5] != 2897 {
			t.Fatalf("incorrect medians after success=%v: %v %v %v", success, live.ttl, live.size, live.ttlSize)
		}
	}
}

func BenchmarkConcurrentQuantileScrapes(b *testing.B) {
	targets := defaultQuantileTargets
	q := newQuantileCollector("test", "bench", "seconds", quantileDimTargets{ttl: targets, size: targets, ttlSize: targets})
	scan := func() {
		samples := q.samples()
		for i := 0; i < 100_000; i++ {
			v := float64((i*7919)%100003 + 1)
			samples.observeTTL(v)
			samples.observeSize(v)
			samples.observeTTLWithSize(v, v)
		}
		q.publish(samples.compute())
	}
	scan()
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
				scan()
			}
		}
	}()
	b.ResetTimer()
	ch := make(chan prometheus.Metric, 3)
	for i := 0; i < b.N; i++ {
		q.Collect(ch)
		<-ch
		<-ch
		<-ch
	}
	b.StopTimer()
	close(stop)
	<-done
}
