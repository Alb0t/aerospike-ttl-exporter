package main

import (
	"context"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	as "github.com/aerospike/aerospike-client-go/v8"
	"github.com/aerospike/aerospike-client-go/v8/types"
	logrus "github.com/sirupsen/logrus"
)

// The SDK maintains its seed connections for the lifetime of the exporter.
type exporter struct {
	config   conf
	client   *as.Client
	registry *histRegistry
	localIPs map[string]bool
}

func localAddresses() (map[string]bool, error) {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil, fmt.Errorf("list local addresses: %w", err)
	}
	ips := make(map[string]bool)
	for _, addr := range addrs {
		if network, ok := addr.(*net.IPNet); ok {
			ips[network.IP.String()] = true
		}
	}
	return ips, nil
}

func getReplicationFactor(n *as.Node, ns string) int64 {
	cmd := fmt.Sprintf("namespace/%s", ns)
	repl := getCount(n, "replication-factor", cmd)
	return repl
}

func countSet(n *as.Node, ns string, set string) int64 {
	repl := getReplicationFactor(n, ns)
	logrus.Debug("Found replication factor=", repl, " for ns ", ns)
	if repl <= 0 {
		logrus.Warn("RF=0? Maybe namespace is typed wrong.")
		return 0
	}
	if set != NullSet {
		cmd := fmt.Sprintf("sets/%s/%s", ns, set)
		objCount := getCount(n, "objects", cmd)
		return (objCount / repl)
	} else {
		// no set specified — scan covers the entire namespace (all sets + null set),
		// so use total namespace object count for percentage calculations.
		cmd := fmt.Sprintf("namespace/%s", ns)
		totalNsObjects := getCount(n, "objects", cmd)
		logrus.Debug("Found total objects=", totalNsObjects, " for namespace ", ns)
		return (totalNsObjects / repl)
	}
}

func getCount(n *as.Node, statKey, cmd string) int64 {
	info, err := n.RequestInfo(as.NewInfoPolicy(), cmd)
	if err != nil {
		logrus.Error("Info request error for getCount:", err)
		return -1
	}
	return countField(info[cmd], statKey)
}

// Missing or malformed counters must not be interpreted as an empty set.
func countField(raw, key string) int64 {
	for _, field := range strings.FieldsFunc(raw, func(r rune) bool { return r == ':' || r == ';' }) {
		if k, v, ok := strings.Cut(field, "="); ok && k == key {
			if count, err := strconv.ParseInt(v, 10, 64); err == nil && count >= 0 {
				return count
			}
			break
		}
	}
	return -1
}

func (e *exporter) localNode() *as.Node {
	if !e.client.IsConnected() {
		return nil
	}
	for _, node := range e.client.GetNodes() {
		if e.config.Service.SkipNodeCheck || e.localIPs[node.GetHost().Name] {
			return node
		}
	}
	return nil
}

func (e *exporter) scan(ctx context.Context) {
	for _, es := range e.registry.snapshot() {
		if ctx.Err() != nil {
			return
		}
		if hs, ok := e.registry.get(es.key()); ok {
			if err := e.scanOne(ctx, es.cfg, hs); err != nil && ctx.Err() == nil {
				logrus.Errorf("scan failed for %s: %v", es.key(), err)
			}
		}
	}
}

func (e *exporter) scanOne(ctx context.Context, element monconf, hs *histSet) error {
	start := time.Now()
	if hs.quantiles != nil {
		hs.quantiles.reset()
	}
	var ttls ttlRange
	err := e.updateStats(ctx, element, hs, &ttls)
	// Scan work must not block discovery. Serialize only the final publication
	// with pruning, and discard results for a removed or replaced collector.
	e.registry.mu.RLock()
	defer e.registry.mu.RUnlock()
	if e.registry.m[nsSetKey(element.Namespace, element.Set)] != hs {
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	scanTimes.WithLabelValues(element.Namespace, element.Set).Set(time.Since(start).Seconds())
	if err != nil {
		return err
	}
	ttls.publish(element.Namespace, element.Set)
	if hs.quantiles != nil {
		hs.quantiles.finalize()
	}
	scanLastUpdated.WithLabelValues(element.Namespace, element.Set).SetToCurrentTime()
	return nil
}

// A record reader is private to one scan, including its timeout settings.
type recordReader struct {
	client     *as.Client
	operations []*as.Operation
	policy     *as.WritePolicy
}

func initRecSizeVars(limits timeouts) ([]*as.Operation, *as.WritePolicy) {
	writePolicy := as.NewWritePolicy(0, 0)
	// Read-only Operate sends ReadTouchTTLPercent, not Expiration. Opt out
	// even when the namespace or set refreshes TTLs by default.
	writePolicy.ReadTouchTTLPercent = -1
	writePolicy.Expiration = as.TTLDontUpdate
	writePolicy.MaxRetries = 10
	writePolicy.SleepBetweenRetries = 334 * time.Millisecond
	writePolicy.TotalTimeout = limits.policyTotal
	writePolicy.SocketTimeout = limits.policySocket

	operations := []*as.Operation{
		as.ExpReadOp("recordsize", as.ExpRecordSize(), as.ExpReadFlagDefault),
	}
	return operations, writePolicy
}

func (r recordReader) measureRecordSize(key *as.Key) (int, error) {
	// Apply the expression to a record
	record, err := r.client.Operate(r.policy, key, r.operations...)

	if err != nil {
		aerr, ok := err.(*as.AerospikeError)
		if ok && aerr.ResultCode == types.KEY_NOT_FOUND_ERROR {
			logrus.Debug("Key not found error. Record was probably deleted or evicted/expired between scan time and metadata read time.")
			return 0, as.ErrKeyNotFound
		}
		return 0, err
	}

	recordsize, rok := record.Bins["recordsize"].(int)

	if !rok {
		return 0, fmt.Errorf("invalid recordsize: %T", record.Bins["recordsize"])
	}

	return recordsize, nil
}

// ttlRange tracks the lowest and highest record TTL (raw seconds) seen during a
// single set's scan, feeding the min/max TTL gauges.
type ttlRange struct {
	min, max uint32
	seen     bool
}

// observe folds one record's TTL (seconds) into the running min/max.
func (r *ttlRange) observe(ttlSec uint32) {
	if !r.seen || ttlSec < r.min {
		r.min = ttlSec
	}
	if !r.seen || ttlSec > r.max {
		r.max = ttlSec
	}
	r.seen = true
}

// publish writes the observed range to the gauges. When no expirable record was
// seen it leaves the prior values untouched, avoiding a misleading 0.
func (r *ttlRange) publish(namespace, set string) {
	if !r.seen {
		return
	}
	minTTLGauge.WithLabelValues(namespace, set).Set(float64(r.min))
	maxTTLGauge.WithLabelValues(namespace, set).Set(float64(r.max))
}

// processRecord includes permanent records in size metrics only. Return any
// metadata failure so an incomplete scan cannot replace the last good summaries.
func (r recordReader) processRecord(rec *as.Result, element monconf, hs *histSet, ttls *ttlRange) (bool, error) {
	expirable := rec.Record.Expiration != as.TTLDontExpire
	needsSize := element.SizeHistogramEnabled || (expirable && element.TTLBytesHistogramEnabled) || (hs.quantiles != nil && hs.quantiles.needsSize())
	var size int
	if needsSize {
		var err error
		size, err = r.measureRecordSize(rec.Record.Key)
		if err != nil && err != as.ErrKeyNotFound {
			return false, err
		}
		if size > 0 {
			if hs.sizes != nil {
				hs.sizes.WithLabelValues().Observe(float64(size))
			}
			if hs.quantiles != nil {
				hs.quantiles.observeSize(float64(size))
			}
		}
	}
	if !expirable {
		return false, nil
	}

	ttls.observe(rec.Record.Expiration)
	expireTime := float64(rec.Record.Expiration) / float64(max(1, hs.modifier))
	if hs.counts != nil {
		hs.counts.WithLabelValues().Observe(expireTime)
	}
	if hs.bytes != nil {
		hs.bytes.addWeight(expireTime, size)
	}
	if hs.quantiles != nil {
		hs.quantiles.observeTTL(expireTime)
		if size > 0 {
			hs.quantiles.observeTTLWithSize(expireTime, float64(size))
		}
	}
	return true, nil
}

func scanPolicy(element monconf, limits timeouts, localNode *as.Node) *as.ScanPolicy {
	scanpol := as.NewScanPolicy()
	scanpol.IncludeBinData = false
	scanpol.TotalTimeout = limits.scanTotal
	scanpol.SocketTimeout = limits.scanSocket
	scanpol.RecordsPerSecond = element.RecordsPerSecond
	switch {
	case element.ScanPercent > 0 && element.ScanPercent < 100:
		scanpol.MaxRecords = sampledMaxRecords(element, localNode, element.Namespace, element.Set)
	case element.ScanPercent >= 100:
		scanpol.MaxRecords = 0
	default:
		scanpol.MaxRecords = int64(max(0, element.Recordcount))
	}
	// The synthetic null set must count ONLY set-less records. A bare set=""
	// scan is namespace-wide, so filter server-side to records whose set name
	// is empty.
	if element.Set == NullSet {
		scanpol.FilterExpression = as.ExpEq(as.ExpSetName(), as.ExpStringVal(""))
	}
	return scanpol
}

// sampledMaxRecords computes the MaxRecords cap approximating ScanPercent
// sampling for a set, falling back to 100 when the computed sample is < 1.
func sampledMaxRecords(element monconf, localNode *as.Node, namespace, set string) int64 {
	setCount := countSet(localNode, namespace, set)
	logrus.Debug("Got setCount of:", setCount, " for localNode=", localNode, ", namespace=", namespace, ", set=", set, ".")
	sampleRecCount := int64(float64(setCount) * element.ScanPercent / 100)
	if sampleRecCount < 1 {
		logrus.Warn("Nonsensical record count calculated:", sampleRecCount, ". Defaulting to 100 records.")
		sampleRecCount = 100
	}
	logrus.Debug("Setting max records to ", sampleRecCount, " based off sample percent ", element.ScanPercent)
	return sampleRecCount
}

func (e *exporter) updateStats(ctx context.Context, element monconf, hs *histSet, ttls *ttlRange) error {
	namespace, set := element.Namespace, element.Set
	localNode := e.localNode()
	if localNode == nil {
		return fmt.Errorf("no connected local Aerospike node")
	}
	if _, err := localNode.WarmUp(5); err != nil {
		return fmt.Errorf("node warmup: %w", err)
	}

	logrus.WithFields(logrus.Fields{
		"namespace": namespace,
		"set":       set,
	}).Info("Begin scan/inspection.")
	limits, err := element.timeouts()
	if err != nil {
		return err
	}
	policy := scanPolicy(element, limits, localNode)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	recs, scanErr := e.client.ScanNode(policy, localNode, namespace, scanSet(set))
	if scanErr != nil {
		return fmt.Errorf("start scan: %w", scanErr)
	}
	ops, readPolicy := initRecSizeVars(limits)
	reader := recordReader{client: e.client, operations: ops, policy: readPolicy}
	counts, err := reader.drainScan(ctx, recs, element, hs, ttls, e.config.Service.Verbose)
	if err != nil {
		return fmt.Errorf("read scan: %w", err)
	}
	logrus.WithFields(logrus.Fields{
		"total(records exported)": counts.exported,
		"totalInspected":          counts.inspected,
		"namespace":               namespace,
		"set":                     set,
	}).Info("Scan complete.")
	return nil
}

// scanCounts holds the per-scan tallies returned by drainScan.
type scanCounts struct {
	exported  int // records counted into the histograms
	inspected int // records pulled from the scan (incl. non-expirable)
}

// drainScan iterates one node's scan result set, feeding each record through
// processRecord, and stops early once the configured Recordcount cap is hit.
func (r recordReader) drainScan(ctx context.Context, recs *as.Recordset, element monconf, hs *histSet, ttls *ttlRange, verbose bool) (scanCounts, error) {
	var c scanCounts
	results := recs.Results()
	for {
		var rec *as.Result
		select {
		case <-ctx.Done():
			cancelScan(recs)
			return c, ctx.Err()
		case next, ok := <-results:
			if !ok {
				return c, ctx.Err()
			}
			rec = next
		}
		if ctx.Err() != nil {
			cancelScan(recs)
			return c, ctx.Err()
		}
		if verbose && element.ReportCount > 0 && c.exported%element.ReportCount == 0 {
			logrus.WithFields(logrus.Fields{"namespace": element.Namespace, "set": element.Set, "exported": c.exported}).Info("Scan progress")
		}
		if rec.Err != nil {
			cancelScan(recs)
			return c, rec.Err
		}
		c.inspected++
		expirable, err := r.processRecord(rec, element, hs, ttls)
		if err != nil {
			cancelScan(recs)
			return c, err
		}
		if expirable {
			c.exported++
		}
		if element.Recordcount > 0 && c.exported >= element.Recordcount {
			logrus.Debug("Retrieved ", c.exported, " records. Which is >= the limit specified of ", element.Recordcount, ". Will terminate query now.")
			cancelScan(recs)
			break
		}
	}
	return c, nil
}

// Close waits for the SDK's producers. A producer may already be blocked
// enqueueing an error on the full results channel, so keep draining until
// the producer closes it, then join the cancellation goroutine.
func cancelScan(recs *as.Recordset) {
	done := make(chan struct{})
	go func() { defer close(done); recs.Close() }()
	for range recs.Results() {
	}
	<-done
}
