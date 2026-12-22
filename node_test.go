package main

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	as "github.com/aerospike/aerospike-client-go/v8"
	"github.com/prometheus/client_golang/prometheus"
)

type infoStub map[string]string

func (n infoStub) RequestInfo(_ *as.InfoPolicy, names ...string) (map[string]string, as.Error) {
	if _, ok := n[names[0]]; !ok {
		return nil, as.ErrTimeout
	}
	return n, nil
}

func TestPopulationEstimates(t *testing.T) {
	ctx := t.Context()
	n := infoStub{
		"namespace/ns": "master_objects=50;objects=100;effective_replication_factor=2",
		"sets/ns":      "set=a:objects=40;set=b:objects=30;",
		"sets/ns/a":    "objects=40",
		"sets/ns/b":    "objects=30",
	}
	for set, want := range map[string]int64{"": 50, "a": 20, "b": 15, NullSet: 15} {
		got, err := estimateSetCount(ctx, n, "ns", set)
		if err != nil || got != want {
			t.Errorf("set %q: %d, %v; want %d", set, got, err, want)
		}
	}
	for _, tc := range []struct{ field, raw, set string }{
		{"namespace/ns", "effective_replication_factor=0", "a"},
		{"namespace/ns", "objects=20", "a"},
		{"sets/ns", "set=:objects=40", NullSet},
		{"sets/ns/a", "objects=invalid", "a"},
		{"sets/ns/a", "objects=90", NullSet},
		{"sets/ns/a", "objects=-1", NullSet},
		{"sets/ns/a", "", "missing"},
	} {
		saved := n[tc.field]
		n[tc.field] = tc.raw
		if _, err := estimateSetCount(ctx, n, "ns", tc.set); err == nil {
			t.Errorf("accepted %+v", tc)
		}
		n[tc.field] = saved
	}
}

// Exercise the full retry window without sleeping or requiring a local server.
func TestInfoBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		_, err := discoverNamespaces(t.Context(), infoStub{})
		elapsed := time.Since(start)
		if !errors.Is(err, as.ErrTimeout) || elapsed < discoveryInfoRetryWindow || elapsed > discoveryInfoRetryWindow+4*time.Second {
			t.Fatalf("unexpected retry result after %s: %v", elapsed, err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		if _, err := discoverSets(ctx, infoStub{}, "ns"); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("retry ignored deadline: %v", err)
		}
	})
}

// Simulate a successful transport response that omitted the requested key.
type incompleteInfo struct{}

func (incompleteInfo) RequestInfo(*as.InfoPolicy, ...string) (map[string]string, as.Error) {
	return map[string]string{"sets/other": ""}, nil
}

func TestMissingSetListingIsNotEmpty(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		if _, err := discoverSets(t.Context(), incompleteInfo{}, "ns"); err == nil || !strings.Contains(err.Error(), "missing response key") {
			t.Fatalf("missing listing must abort discovery, got %v", err)
		}
		sets, err := discoverSets(t.Context(), infoStub{"sets/ns": ""}, "ns")
		if err != nil || len(sets) != 0 {
			t.Fatalf("explicitly empty listing: %v, %v", sets, err)
		}
	})
}

func TestDiscoveryInfoResponses(t *testing.T) {
	ctx := t.Context()
	const histogram = "histogram:namespace=ns;set=b;type=ttl"
	n := infoStub{"namespaces": "ns;", "namespace/ns": "default-ttl=120", histogram: "hist-unavailable"}
	names, err := discoverNamespaces(ctx, n)
	if err != nil || len(names) != 1 || names[0] != "ns" {
		t.Fatal(names, err)
	}
	ttl, err := discoverDefaultTTL(ctx, n, "ns")
	if err != nil || ttl != 120 {
		t.Fatal(ttl, err)
	}
	e := exporter{}
	e.config.setDefaults()
	build := func() (effectiveSet, error) { return e.buildSetEntry(ctx, n, "ns", "b", ttl) }
	if _, err := build(); err == nil {
		t.Fatal("accepted unavailable auto-fit histogram")
	}
	n[histogram] = "bucket-width=10:buckets=0,2,0"
	set, err := build()
	if err != nil || set.ttlUnit != "seconds" || set.buckets[0] != 10 || set.buckets[len(set.buckets)-1] != 20 {
		t.Fatal(set, err)
	}
	n[histogram] = "hist-unavailable"
	e.config.Monitor = []monconfOverride{{Namespace: "ns", Set: "b", TTLBuckets: &bucketConfig{Mode: "static", Static: []string{"1h", "2h"}}}}
	set, err = build()
	if err != nil || set.modifier != 3600 {
		t.Fatal("explicit override required live histogram", set, err)
	}
	n["namespaces"] = ";"
	n["namespace/ns"] = "objects=25"
	if _, err := discoverNamespaces(ctx, n); err == nil {
		t.Error("empty listing would prune all namespaces")
	}
	if _, err := discoverDefaultTTL(ctx, n, "ns"); err == nil {
		t.Error("missing default TTL interpreted as permanent")
	}
}

type metadataStub struct {
	t    *testing.T
	size any
	err  as.Error
}

func (m metadataStub) Operate(p *as.WritePolicy, _ *as.Key, ops ...*as.Operation) (*as.Record, as.Error) {
	if p.ReadTouchTTLPercent != -1 || len(ops) != 1 {
		m.t.Fatal("unexpected metadata policy or operations")
	}
	if m.err != nil {
		return nil, m.err
	}
	return &as.Record{Bins: as.BinMap{"recordsize": m.size}}, nil
}

func TestScanMetadata(t *testing.T) {
	cfg := monconf{SizeHistogramEnabled: true, TTLBytesHistogramEnabled: true, SizeBuckets: bucketConfig{Mode: "static", Static: []string{"256"}}}
	ops, p := initRecSizeVars(timeouts{})
	for _, tc := range []struct {
		name    string
		result  metadataStub
		failure bool
		sizes   int
	}{
		{"ok", metadataStub{size: 128}, false, 1},
		{"expired between scan and read", metadataStub{err: as.ErrKeyNotFound}, false, 0},
		{"timeout", metadataStub{err: as.ErrTimeout}, true, 0},
		{"unexpected type", metadataStub{size: "128"}, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hs := buildHistSet(prometheus.NewRegistry(), effectiveSet{cfg: cfg, expirable: true, ttlUnit: "seconds", buckets: []float64{60}}, "")
			observed := scanObservations{quantileSamples: hs.quantiles.samples()}
			tc.result.t = t
			reader := recordReader{client: tc.result, operations: ops, policy: p}
			rec := &as.Result{Record: &as.Record{Expiration: 30}}
			exported, err := reader.processRecord(rec, cfg, hs, &observed)
			if (err != nil) != tc.failure || exported == tc.failure || len(observed.size) != tc.sizes || len(observed.ttlSize) != tc.sizes || observed.seen != exported {
				t.Fatalf("exported=%v err=%v observations=%+v", exported, err, observed)
			}
		})
	}
}

func TestInvalidStartup(t *testing.T) {
	for _, tc := range []struct {
		service serviceConf
		want    string
	}{
		{serviceConf{FrequencySecs: -1}, "scheduler intervals"},
		{serviceConf{AutoDiscover: true, DiscoveryIntervalSecs: -1}, "scheduler intervals"},
		{serviceConf{AuthMode: "unknown"}, "configure Aerospike"},
	} {
		cfg := conf{Service: tc.service}
		cfg.setDefaults()
		if err := run(t.Context(), cfg); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("got %v; want %s", err, tc.want)
		}
	}
}
