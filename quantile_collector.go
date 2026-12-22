package main

import (
	"math"
	"sort"
	"sync/atomic"

	"github.com/prometheus/client_golang/prometheus"
)

var defaultQuantileTargets = []float64{0.20, 0.50, 0.90, 0.99}

// resolveQuantileTargets returns the effective quantile list. nil (unconfigured)
// falls back to defaults; an explicit empty list disables quantiles entirely.
func resolveQuantileTargets(configured []float64) []float64 {
	if configured == nil {
		return defaultQuantileTargets
	}
	return configured
}

// resolvePerDimensionTargets resolves a per-dimension target list, falling back
// to the blanket quantileTargets when the per-dimension list is nil.
func resolvePerDimensionTargets(perDimension, blanket []float64) []float64 {
	if perDimension != nil {
		return perDimension
	}
	return resolveQuantileTargets(blanket)
}

var quantileRefreshTS = prometheus.NewGaugeVec(
	prometheus.GaugeOpts{
		Namespace: "aerospike_ttl",
		Name:      "quantile_last_refresh_success_ts",
		Help:      "Unix epoch seconds when quantile summaries were last successfully computed.",
	},
	[]string{"namespace", "set"},
)

// quantileCollector retains only completed summaries. A scrape loads all
// dimensions together even if a scan finishes while the scrape is running.
type quantileCollector struct {
	live                  atomic.Pointer[quantileSnapshot]
	namespace, set        string
	targets               quantileDimTargets
	ttlD, sizeD, ttlSizeD *prometheus.Desc
}

type quantileSnapshot struct {
	ttl, size, ttlSize *quantileResult
}

// One scan owns all raw observations. No published result references them.
type quantileSamples struct {
	targets   quantileDimTargets
	ttl, size []float64
	ttlSize   []weightedObs
}

type quantileResult struct {
	count     uint64
	sum       float64
	quantiles map[float64]float64
}

type weightedObs struct {
	value  float64
	weight float64
}

// quantileDimTargets holds the per-dimension target slices used to construct a
// quantileCollector. A nil slice disables that dimension entirely.
type quantileDimTargets struct {
	ttl     []float64
	size    []float64
	ttlSize []float64
}

// anyEnabled returns true when at least one dimension has targets.
func (d quantileDimTargets) anyEnabled() bool {
	return len(d.ttl) > 0 || len(d.size) > 0 || len(d.ttlSize) > 0
}

func newQuantileCollector(namespace, set, ttlUnit string, dims quantileDimTargets) *quantileCollector {
	qc := &quantileCollector{
		namespace: namespace,
		set:       set,
		targets:   dims,
	}
	if len(dims.ttl) > 0 {
		qc.ttlD = prometheus.NewDesc(
			"aerospike_ttl_expiry_count_quantiles",
			"Exact quantile summary of record TTLs from the most recent complete scan.",
			nil,
			prometheus.Labels{"namespace": namespace, "set": set, "ttlUnit": ttlUnit},
		)
	}
	if len(dims.size) > 0 {
		qc.sizeD = prometheus.NewDesc(
			"aerospike_ttl_size_bytes_quantiles",
			"Exact quantile summary of record sizes (bytes) from the most recent complete scan.",
			nil,
			prometheus.Labels{"namespace": namespace, "set": set},
		)
	}
	if len(dims.ttlSize) > 0 {
		qc.ttlSizeD = prometheus.NewDesc(
			"aerospike_ttl_expiry_bytes_quantiles",
			"Exact quantile summary of record TTLs weighted by record size (bytes) from the most recent complete scan.",
			nil,
			prometheus.Labels{"namespace": namespace, "set": set, "ttlUnit": ttlUnit},
		)
	}
	return qc
}

func (q *quantileCollector) samples() quantileSamples {
	if q == nil {
		return quantileSamples{}
	}
	return quantileSamples{targets: q.targets}
}

func (s *quantileSamples) observeTTL(v float64) {
	if len(s.targets.ttl) > 0 {
		s.ttl = append(s.ttl, v)
	}
}

func (s *quantileSamples) observeSize(v float64) {
	if len(s.targets.size) > 0 {
		s.size = append(s.size, v)
	}
}

func (s *quantileSamples) observeTTLWithSize(ttl, size float64) {
	if len(s.targets.ttlSize) > 0 {
		s.ttlSize = append(s.ttlSize, weightedObs{value: ttl, weight: size})
	}
}

func (q *quantileCollector) needsSize() bool {
	return len(q.targets.size) > 0 || len(q.targets.ttlSize) > 0
}

func (s *quantileSamples) compute() *quantileSnapshot {
	return &quantileSnapshot{
		ttl:     computeQuantiles(s.ttl, s.targets.ttl),
		size:    computeQuantiles(s.size, s.targets.size),
		ttlSize: computeWeightedQuantiles(s.ttlSize, s.targets.ttlSize),
	}
}

func (q *quantileCollector) publish(snapshot *quantileSnapshot) {
	q.live.Store(snapshot)
	quantileRefreshTS.WithLabelValues(q.namespace, q.set).SetToCurrentTime()
}

func computeQuantiles(data []float64, targets []float64) *quantileResult {
	if len(data) == 0 {
		return nil
	}
	sort.Float64s(data)
	var sum float64
	for _, v := range data {
		sum += v
	}
	qm := make(map[float64]float64, len(targets))
	for _, qt := range targets {
		qm[qt] = exactQuantile(data, qt)
	}
	return &quantileResult{count: uint64(len(data)), sum: sum, quantiles: qm}
}

func computeWeightedQuantiles(data []weightedObs, targets []float64) *quantileResult {
	if len(data) == 0 {
		return nil
	}
	sort.Slice(data, func(i, j int) bool { return data[i].value < data[j].value })
	var totalWeight float64
	for _, o := range data {
		totalWeight += o.weight
	}
	qm := make(map[float64]float64, len(targets))
	for _, qt := range targets {
		qm[qt] = weightedQuantile(data, totalWeight, qt)
	}
	return &quantileResult{count: uint64(len(data)), sum: totalWeight, quantiles: qm}
}

func weightedQuantile(sorted []weightedObs, totalWeight, q float64) float64 {
	threshold := q * totalWeight
	var cum float64
	for _, o := range sorted {
		cum += o.weight
		if cum >= threshold {
			return o.value
		}
	}
	return sorted[len(sorted)-1].value
}

func exactQuantile(sorted []float64, q float64) float64 {
	if len(sorted) == 0 {
		return math.NaN()
	}
	idx := q * float64(len(sorted)-1)
	lower := int(math.Floor(idx))
	upper := int(math.Ceil(idx))
	if lower == upper || upper >= len(sorted) {
		return sorted[lower]
	}
	frac := idx - float64(lower)
	return sorted[lower]*(1-frac) + sorted[upper]*frac
}

func (q *quantileCollector) Describe(ch chan<- *prometheus.Desc) {
	if q.ttlD != nil {
		ch <- q.ttlD
	}
	if q.sizeD != nil {
		ch <- q.sizeD
	}
	if q.ttlSizeD != nil {
		ch <- q.ttlSizeD
	}
}

func (q *quantileCollector) Collect(ch chan<- prometheus.Metric) {
	snapshot := q.live.Load()
	if snapshot == nil {
		return
	}
	if snapshot.ttl != nil {
		ch <- summaryMetric(q.ttlD, snapshot.ttl)
	}
	if snapshot.size != nil {
		ch <- summaryMetric(q.sizeD, snapshot.size)
	}
	if snapshot.ttlSize != nil {
		ch <- summaryMetric(q.ttlSizeD, snapshot.ttlSize)
	}
}

func summaryMetric(desc *prometheus.Desc, r *quantileResult) prometheus.Metric {
	return prometheus.MustNewConstSummary(desc, r.count, r.sum, r.quantiles)
}
