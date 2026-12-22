package main

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	as "github.com/aerospike/aerospike-client-go/v8"
	logrus "github.com/sirupsen/logrus"
)

// NullSet is the Prometheus label value for set-less (null-set) records.
// Aerospike represents the null set as "", but an empty Prometheus label is
// indistinguishable from an absent label, so we use an explicit sentinel.
const NullSet = "NULLSET"

// Named sets matching the reserved label gain one leading tilde. Escaping
// the entire family (~NULLSET, ~~NULLSET, ...) keeps this mapping reversible.
func namedSetLabel(raw string) string {
	if strings.TrimLeft(raw, "~") == NullSet {
		return "~" + raw
	}
	return raw
}

// scanSet returns the Aerospike set name to pass to the client.  NullSet is
// mapped back to "" because the Aerospike client treats "" as "no set filter".
func scanSet(set string) string {
	if set == NullSet {
		return ""
	}
	if strings.TrimLeft(set, "~") == NullSet {
		return set[1:]
	}
	return set
}

// parseNamespaces parses the semicolon-delimited response of the Aerospike
// "namespaces" info call into a list of namespace names, dropping empties.
func parseNamespaces(raw string) []string {
	var out []string
	for _, ns := range strings.Split(raw, ";") {
		if ns != "" {
			out = append(out, ns)
		}
	}
	return out
}

// parseSetNames parses the response of "sets/<ns>" (semicolon-delimited
// records, each a colon-delimited list of k=v pairs) into the set names.
func parseSetNames(raw string) []string {
	var out []string
	for _, rec := range strings.Split(raw, ";") {
		if name, ok := setNameFromRecord(rec); ok {
			out = append(out, name)
		}
	}
	return out
}

// setNameFromRecord extracts the set= value from one colon-delimited record of
// a "sets/<ns>" response; ok is false when the record carries no set name
// (including the empty record a trailing semicolon produces).
func setNameFromRecord(rec string) (string, bool) {
	for _, kv := range strings.Split(rec, ":") {
		if name, ok := strings.CutPrefix(kv, "set="); ok {
			return name, true
		}
	}
	return "", false
}

// parseNamespaceField extracts an integer-valued field (e.g. "default-ttl")
// from the semicolon-delimited "namespace/<ns>" info response.
func parseNamespaceField(raw, key string) (int, bool) {
	v, ok := infoKV(raw, ";")[key]
	if !ok {
		return 0, false
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0, false
	}
	return n, true
}

// infoKV splits an Aerospike info response into its key=value pairs, using sep
// as the record delimiter (";" for the namespace/<ns> response, ":" for a
// histogram response). Pairs without an "=" are skipped.
func infoKV(raw, sep string) map[string]string {
	m := make(map[string]string)
	for _, kv := range strings.Split(raw, sep) {
		if k, v, ok := strings.Cut(kv, "="); ok {
			m[k] = v
		}
	}
	return m
}

// discoveryInfoRetryWindow bounds how long reqInfo retries a failing info call
// before giving up. Transient node/network blips would otherwise drop the set's
// series for a cycle (flapping); we retry with backoff instead, and once the
// window is exhausted the error propagates up so the discovery pass is skipped
// and the previous registry kept — a blip must not kill a healthy exporter.
const discoveryInfoRetryWindow = 30 * time.Second

type infoNode interface {
	RequestInfo(*as.InfoPolicy, ...string) (map[string]string, as.Error)
}

// reqInfo issues a single asinfo command, retrying with exponential backoff on
// error until discoveryInfoRetryWindow elapses, then returning the last error.
func reqInfo(ctx context.Context, n infoNode, cmd string) (string, error) {
	deadline := time.Now().Add(discoveryInfoRetryWindow)
	backoff := 500 * time.Millisecond
	for {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		info, err := n.RequestInfo(as.NewInfoPolicy(), cmd)
		if err == nil {
			return info[cmd], nil
		}
		if !time.Now().Before(deadline) {
			return "", fmt.Errorf("info command %q failed after %s: %w", cmd, discoveryInfoRetryWindow, err)
		}
		logrus.Warnf("Discovery: info command %q failed (%v); retrying in %s", cmd, err, backoff)
		select {
		case <-time.After(backoff):
		case <-ctx.Done():
			return "", ctx.Err()
		}
		if backoff < 4*time.Second {
			backoff *= 2
		}
	}
}

// discoverNamespaces lists the namespaces present on the node.
func discoverNamespaces(ctx context.Context, n infoNode) ([]string, error) {
	raw, err := reqInfo(ctx, n, "namespaces")
	if err != nil {
		return nil, err
	}
	names := parseNamespaces(raw)
	if len(names) == 0 {
		return nil, fmt.Errorf("empty namespace list")
	}
	return names, nil
}

// discoverSets lists the named sets in a namespace (excludes the null set).
func discoverSets(ctx context.Context, n infoNode, ns string) ([]string, error) {
	raw, err := reqInfo(ctx, n, "sets/"+ns)
	if err != nil {
		return nil, err
	}
	for _, record := range strings.Split(raw, ";") {
		if record != "" {
			if name, ok := setNameFromRecord(record); !ok || name == "" {
				return nil, fmt.Errorf("invalid set listing for %s: %q", ns, record)
			}
		}
	}
	return parseSetNames(raw), nil
}

// setlessCount subtracts named sets from the namespace inventory. The
// observations are not atomic, so discard inconsistent or incomplete passes.
func setlessCount(ctx context.Context, n infoNode, ns string, namedSets []string) (int64, error) {
	remaining, err := getCount(n, "objects", "namespace/"+ns)
	if err != nil {
		return 0, err
	}
	for _, s := range namedSets {
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		c, err := getCount(n, "objects", "sets/"+ns+"/"+s)
		if err != nil {
			return 0, err
		}
		remaining -= c
		if remaining < 0 {
			return 0, fmt.Errorf("inconsistent namespace and set counts for %s", ns)
		}
	}
	return remaining, nil
}

// A positive difference can be caused by concurrent deletes, and a negative
// one by inserts. Confirm membership on this node before adding a synthetic
// series. Even an exact zero needs confirmation before pruning a live series.
// An inconclusive probe must not block named sets or change prior membership.
func includeSetless(previous bool, count int64, countErr error, probe func() (bool, error)) (bool, error) {
	if !previous && countErr == nil && count == 0 {
		return false, nil
	}
	found, err := probe()
	if err != nil {
		return previous, err
	}
	return found, nil
}

// MaxRecords bounds returned matches, not records visited by the server.
// Bound the cost of searching a sparse namespace with a short deadline too.
func (e *exporter) probeSetless(ctx context.Context, n *as.Node, ns string) (bool, error) {
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	p := scanPolicy(monconf{Set: NullSet, Recordcount: 1}, timeouts{scanTotal: time.Second, scanSocket: time.Second}, 0)
	p.MaxRetries = 0
	recs, err := e.client.ScanNode(p, n, ns, "")
	if err != nil {
		return false, err
	}
	select {
	case <-ctx.Done():
		cancelScan(recs)
		return false, ctx.Err()
	case result, ok := <-recs.Results():
		if !ok {
			return false, nil
		}
		cancelScan(recs)
		if result.Err != nil {
			return false, result.Err
		}
		return true, nil
	}
}

// discoverDefaultTTL reads the namespace default-ttl in seconds (0 = never).
func discoverDefaultTTL(ctx context.Context, n infoNode, ns string) (int, error) {
	raw, err := reqInfo(ctx, n, "namespace/"+ns)
	if err != nil {
		return 0, err
	}
	ttl, ok := parseNamespaceField(raw, "default-ttl")
	if !ok {
		return 0, fmt.Errorf("missing default-ttl for %s", ns)
	}
	return ttl, nil
}

// discoverTTLHistogram fetches the ttl-type histogram for a set. The NULLSET
// label selects the namespace-level histogram (used for the null set).
func discoverTTLHistogram(ctx context.Context, n infoNode, ns, set string) (bucketWidthSec int, buckets []int64, err error) {
	cmd := "histogram:namespace=" + ns + ";type=ttl"
	if set != NullSet {
		cmd = "histogram:namespace=" + ns + ";set=" + scanSet(set) + ";type=ttl"
	}
	raw, err := reqInfo(ctx, n, cmd)
	if err != nil {
		return 0, nil, err
	}
	return parseTTLHistogram(raw)
}

// Retry incomplete passes without waiting for the full refresh interval.
// At startup the first successful pass triggers the initial scan immediately.
func (e *exporter) runDiscovery(ctx context.Context) {
	retryDiscovery(ctx, time.Second, min(30*time.Second, time.Duration(e.config.Service.DiscoveryIntervalSecs)*time.Second), e.discover)
}

func retryDiscovery(ctx context.Context, delay, limit time.Duration, pass func(context.Context) bool) {
	for ctx.Err() == nil && !pass(ctx) {
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
			delay = min(delay*2, limit)
		}
	}
}

// discover performs one full discovery pass: enumerate namespaces and sets,
// read each set's default-ttl and ttl histogram, build the effective set list
// (applying defaults + per-set overrides), reconcile the collector registry,
// and atomically publish the list for the scan runner. It is the scheduled
// discovery tick and is also run once synchronously at startup.
func (e *exporter) discover(ctx context.Context) bool {
	n := e.localNode()
	if n == nil {
		logrus.Error("Discovery: did not find local node, skipping pass")
		return false
	}

	namespaces, err := discoverNamespaces(ctx, n)
	if err != nil {
		logrus.Error("Discovery: failed to list namespaces:", err)
		return false
	}

	var sets []effectiveSet
	defaults := make(map[string]int, len(namespaces))
	for _, ns := range namespaces {
		ttl, err := discoverDefaultTTL(ctx, n, ns)
		if err != nil {
			logrus.Errorf("Discovery: default-ttl lookup failed for %s: %v", ns, err)
			return false
		}
		defaults[ns] = ttl
		nsSets, err := e.discoverNamespaceSets(ctx, n, ns, ttl)
		if err != nil {
			logrus.Errorf("Discovery: pass aborted (keeping previous registry): %v", err)
			return false
		}
		sets = append(sets, nsSets...)
	}

	// Publish only after the entire discovery pass succeeds.
	for ns, ttl := range defaults {
		defaultTTLGauge.WithLabelValues(ns).Set(float64(ttl))
	}
	e.registry.reconcile(sets)
	logrus.Infof("Discovery: reconciled %d set(s) across %d namespace(s)", len(sets), len(namespaces))
	return true
}

// discoverNamespaceSets builds the effective set list for one namespace: every
// named set plus the synthetic null set, each fit to its observed ttl histogram.
// Any info failure (reqInfo already retried for the full window) returns an
// error so the caller skips the whole pass and keeps the previous registry,
// rather than reconciling against a partial set list and pruning healthy sets.
func (e *exporter) discoverNamespaceSets(ctx context.Context, n *as.Node, ns string, defaultTTL int) ([]effectiveSet, error) {
	setNames, err := discoverSets(ctx, n, ns)
	if err != nil {
		return nil, fmt.Errorf("set listing failed for %s: %w", ns, err)
	}
	// Only add the synthetic null set when the namespace actually has set-less
	// records; otherwise a set="" scan would just re-cover the named sets (it is
	// namespace-wide) and double-count. The scan itself is filtered to set-less
	// records server-side (see scanPolicy).
	count, countErr := setlessCount(ctx, n, ns, setNames)
	_, previous := e.registry.get(nsSetKey(ns, NullSet))
	setless, err := includeSetless(previous, count, countErr, func() (bool, error) { return e.probeSetless(ctx, n, ns) })
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		logrus.Warnf("Discovery: setless check for %s failed, retaining prior membership: %v", ns, err)
	}
	for i, name := range setNames {
		setNames[i] = namedSetLabel(name)
	}
	if setless {
		setNames = append(setNames, NullSet)
	} else {
		logrus.Debugf("Discovery: %s — no set-less records, skipping null set", ns)
	}

	out := make([]effectiveSet, 0, len(setNames))
	for _, set := range setNames {
		es, err := e.buildSetEntry(ctx, n, ns, set, defaultTTL)
		if err != nil {
			return nil, err
		}
		out = append(out, es)
	}
	return out, nil
}

// buildSetEntry resolves one discovered ns:set into its effectiveSet: fetch the
// set's ttl histogram, overlay any monitor override on the discovery defaults,
// and resolve its buckets.
func (e *exporter) buildSetEntry(ctx context.Context, n infoNode, ns, set string, defaultTTL int) (effectiveSet, error) {
	ovr := findOverride(e.config.Monitor, ns, set)
	buckets := e.config.Service.DiscoveryDefaults.TTLBuckets
	if ovr != nil && ovr.TTLBuckets != nil {
		buckets = *ovr.TTLBuckets
	}
	var width int
	var hist []int64
	if buckets.automatic() {
		var err error
		width, hist, err = discoverTTLHistogram(ctx, n, ns, set)
		if err != nil {
			return effectiveSet{}, fmt.Errorf("ttl histogram failed for %s:%s: %w", ns, set, err)
		}
	}
	paddingPct := e.config.Service.DiscoveryRangePaddingPct
	outlierPct := e.config.Service.DiscoveryOutlierPct
	es := buildEffectiveSet(ns, set, width, hist, defaultTTL,
		e.config.Service.DiscoveryDefaults, ovr, e.config.Service.DiscoveryBucketCount,
		paddingPct, outlierPct)
	logDiscoveredSet(ns, set, defaultTTL, width, hist, paddingPct, outlierPct, es)
	return es, nil
}

// logDiscoveredSet emits the one-line discovery summary for a ns:set, plus
// debug-level detail (when auto-fitting) about how its TTL bucket range was
// derived. set=="" is rendered as the synthetic null set.
func logDiscoveredSet(ns, set string, defaultTTL, bucketWidthSec int, hist []int64, paddingPct int, outlierPct float64, es effectiveSet) {
	label := ns + ":" + set
	if set == NullSet {
		label = ns + ":(null)"
	}
	if !es.expirable {
		logrus.Infof("Discovery: %s — non-expirable (default-ttl=0, histogram empty), skipping TTL histogram", label)
		return
	}
	lo, hi := es.buckets[0], es.buckets[len(es.buckets)-1]
	if mode := es.cfg.TTLBuckets.Mode; mode != "" && mode != "auto" {
		logrus.Infof("Discovery: %s — %s ttlBuckets: %d buckets [%.1f..%.1f] %s (from config)",
			label, mode, len(es.buckets), lo, hi, es.ttlUnit)
		return
	}
	logAutoFitDetails(label, defaultTTL, bucketWidthSec, hist, paddingPct, outlierPct)
	logrus.Infof("Discovery: %s — %d buckets [%.1f..%.1f] %s (default-ttl=%ds)",
		label, len(es.buckets), lo, hi, es.ttlUnit, defaultTTL)
}

// logAutoFitDetails debug-logs the derivation of an auto-fit TTL range: the
// populated histogram span, the padding applied, and the resulting display unit.
func logAutoFitDetails(label string, defaultTTL, bucketWidthSec int, hist []int64, paddingPct int, outlierPct float64) {
	minSec, maxSec, ok := populatedRangeSec(bucketWidthSec, hist, outlierPct)
	if !ok {
		logrus.Debugf("Discovery: %s — histogram empty, falling back to default-ttl=%ds as range [0, %d]",
			label, defaultTTL, defaultTTL)
	} else {
		logrus.Debugf("Discovery: %s — histogram bucket-width=%ds, populated range [%d, %d]s (buckets %d–%d of %d, outlierPct=%.1f%%)",
			label, bucketWidthSec, minSec, maxSec, minSec/bucketWidthSec, maxSec/bucketWidthSec, len(hist), outlierPct)
	}
	unpaddedMax := maxSec
	if !ok {
		unpaddedMax = defaultTTL
	}
	paddedMax := unpaddedMax + unpaddedMax*paddingPct/100
	logrus.Debugf("Discovery: %s — padding %d%% extends max %ds → %ds", label, paddingPct, unpaddedMax, paddedMax)
	unit, mod := pickUnit(paddedMax)
	logrus.Debugf("Discovery: %s — pickUnit(%ds) → %s (÷%d)", label, paddedMax, unit, mod)
}

// findOverride returns the monitor entry matching ns:set exactly, or nil if the
// user configured no override for that set.
func findOverride(list []monconfOverride, ns, set string) *monconfOverride {
	for i := range list {
		if list[i].Namespace == ns && list[i].Set == set {
			return &list[i]
		}
	}
	return nil
}

// buildEffectiveSet combines the observed TTL histogram fit with the merged
// scan/perf/feature config to produce the fully-resolved effectiveSet for one
// ns:set. defaults supply the base config; override (if non-nil) overlays it
// field-by-field. n is the discovery bucket count. A non-expirable set carries
// nil buckets and expirable=false so the registry skips its TTL histograms.
func buildEffectiveSet(ns, set string, bucketWidthSec int, histBuckets []int64, defaultTTL int, defaults monconf, override *monconfOverride, n, paddingPct int, outlierPct float64) effectiveSet {
	cfg := defaults
	if override != nil {
		cfg = override.resolve(defaults)
	}
	cfg.Namespace = ns
	cfg.Set = set

	buckets, unit, modifier, expirable := ttlBucketsFrom(
		cfg.TTLBuckets, bucketWidthSec, histBuckets, defaultTTL, n, paddingPct, outlierPct)

	return effectiveSet{
		namespace: ns,
		set:       set,
		buckets:   buckets,
		ttlUnit:   unit,
		modifier:  modifier,
		expirable: expirable,
		cfg:       cfg,
	}
}

// parseTTLHistogram parses the colon-delimited response of an Aerospike
// "histogram:...;type=ttl" info call, e.g.
//
//	units=seconds:hist-width=86400:bucket-width=864:buckets=0,0,5,10,0
//
// It returns the per-bucket width in seconds and the per-bucket record counts.
// Field order is not assumed. An error is returned if bucket-width or buckets
// are absent or malformed.
func parseTTLHistogram(raw string) (bucketWidthSec int, buckets []int64, err error) {
	fields := infoKV(raw, ":")

	widthStr, ok := fields["bucket-width"]
	if !ok {
		return 0, nil, fmt.Errorf("ttl histogram missing bucket-width: %q", raw)
	}
	bucketWidthSec, err = strconv.Atoi(widthStr)
	if err != nil {
		return 0, nil, fmt.Errorf("bad bucket-width %q: %w", widthStr, err)
	}

	if bucketWidthSec <= 0 {
		return 0, nil, fmt.Errorf("invalid bucket width %d", bucketWidthSec)
	}
	bucketsStr, ok := fields["buckets"]
	if !ok || bucketsStr == "" {
		return 0, nil, fmt.Errorf("ttl histogram missing buckets: %q", raw)
	}
	for _, c := range strings.Split(bucketsStr, ",") {
		n, perr := strconv.ParseInt(c, 10, 64)
		if perr != nil {
			return 0, nil, fmt.Errorf("bad bucket count %q: %w", c, perr)
		}
		if n < 0 {
			return 0, nil, fmt.Errorf("negative bucket count %d", n)
		}
		buckets = append(buckets, n)
	}
	return bucketWidthSec, buckets, nil
}
