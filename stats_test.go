package main

import (
	"context"
	"strings"
	"testing"
	"time"

	as "github.com/aerospike/aerospike-client-go/v8"
	"gopkg.in/yaml.v3"
)

func TestPerScanPolicy(t *testing.T) {
	m := staticDefaults()
	m.Set = NullSet
	m.RecordsPerSecond = 55
	m.Recordcount = 20
	first := scanPolicy(m, timeouts{scanTotal: 3 * time.Second}, 0)
	second := scanPolicy(staticDefaults(), timeouts{}, 0)
	if first == second || first.FilterExpression == nil || second.FilterExpression != nil || first.TotalTimeout != 3*time.Second || first.MaxRecords != 20 || first.RecordsPerSecond != 55 || first.IncludeBinData {
		t.Fatal("unexpected or shared scan policy")
	}
}

func TestPeriodicCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	count := 0
	periodic(ctx, time.Millisecond, func(context.Context) { count++; cancel() })
	if count != 1 {
		t.Fatalf("got %d callbacks", count)
	}
}

func TestCancelledDiscovery(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := reqInfo(ctx, nil, "namespaces"); err != context.Canceled {
		t.Fatalf("got %v", err)
	}
}

func TestMetadataReadPolicy(t *testing.T) {
	m := staticDefaults()
	m.PolicyTotalTimeout = "3s"
	m.PolicySocketTimeout = "150ms"
	limits, err := m.timeouts()
	if err != nil {
		t.Fatal(err)
	}
	_, p := initRecSizeVars(limits)
	if p.ReadTouchTTLPercent != -1 || p.Expiration != as.TTLDontUpdate || p.TotalTimeout != 3*time.Second || p.SocketTimeout != 150*time.Millisecond || p.SleepBetweenRetries != 334*time.Millisecond {
		t.Errorf("unexpected metadata policy: %+v", p)
	}
}

func TestInvalidTimeouts(t *testing.T) {
	for _, tc := range []struct{ key, val string }{
		{"scanTotalTimeout", "invalid"}, {"scanSocketTimeout", "-1s"}, {"policyTotalTimeout", "1x"}, {"policySocketTimeout", "-1m"},
	} {
		var o monconfOverride
		if err := yaml.Unmarshal([]byte(tc.key+": "+tc.val), &o); err != nil {
			t.Fatal(err)
		}
		if _, err := o.resolve(staticDefaults()).timeouts(); err == nil || !strings.Contains(err.Error(), tc.key) {
			t.Errorf("expected error for %s, got %v", tc.key, err)
		}
	}
}

func TestCountField(t *testing.T) {
	for raw, want := range map[string]int64{
		"objects=0;foo=1": 0, "other_objects=12:objects=23;": 23, "objects=-1": -1,
		"objects=bad": -1, "ERROR:namespace unavailable": -1, "objects": -1,
	} {
		if got, err := countField(raw, "objects"); (err != nil) != (want < 0) || (err == nil && got != want) {
			t.Errorf("countField(%q) = %d, want %d", raw, got, want)
		}
	}
}

func TestRecordLimit(t *testing.T) {
	for _, tc := range []struct {
		cap              int
		pct              float64
		population, want int64
	}{
		{-1, 0, 0, 0}, {30, 100, 0, 30}, {30, 25, 1000, 30}, {30, 25, 80, 20}, {-1, 1, 20, 1}, {-1, 25, 0, 1}, {0, 100, 0, 0},
	} {
		if got := recordLimit(monconf{Recordcount: tc.cap, ScanPercent: tc.pct}, tc.population); got != tc.want {
			t.Errorf("%+v got %d", tc, got)
		}
	}
}

type testStream struct {
	records chan *as.Result
	stopped bool
}

func (s *testStream) Results() <-chan *as.Result { return s.records }
func (s *testStream) Close() as.Error            { s.stopped = true; return nil }

func TestDrainScan(t *testing.T) {
	permanent := &as.Result{Record: &as.Record{Expiration: as.TTLDontExpire}}
	expiring := &as.Result{Record: &as.Record{Expiration: 500}}
	failure := &as.Result{Err: as.ErrKeyNotFound}
	for _, tc := range []struct {
		name    string
		records []*as.Result
		limit   int64
		want    scanCounts
		err     error
	}{
		{"permanent counts toward cap", []*as.Result{permanent, expiring}, 1, scanCounts{inspected: 1}, nil},
		{"mixed", []*as.Result{permanent, expiring}, 0, scanCounts{inspected: 2, exported: 1}, nil},
		{"stream failure", []*as.Result{expiring, failure, permanent}, 0, scanCounts{inspected: 1, exported: 1}, as.ErrKeyNotFound},
		{"shutdown", []*as.Result{expiring}, 0, scanCounts{}, context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tc.err == context.Canceled {
				cancel()
			}
			stream := &testStream{records: make(chan *as.Result, len(tc.records))}
			for _, rec := range tc.records {
				stream.records <- rec
			}
			close(stream.records)
			var observed scanObservations
			got, err := (recordReader{}).drainScan(ctx, stream, tc.limit, monconf{}, &histSet{}, &observed, false)
			if got != tc.want || err != tc.err {
				t.Fatalf("got %+v, %v; want %+v, %v", got, err, tc.want, tc.err)
			}
			if observed.seen != (got.exported > 0) {
				t.Error("TTL observations disagree with expiring count")
			}
			if stream.stopped != (tc.limit > 0 || tc.err != nil) || len(stream.records) != 0 {
				t.Error("incorrect stream cancellation or incomplete drain")
			}
		})
	}
}
