package main

import (
	"flag"
	"fmt"
	"os"

	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"gopkg.in/yaml.v3"
	"math"
)

// buildVersion and buildCommit are injected at release time by goreleaser
// (ldflags -X main.buildVersion={{.Version}} -X main.buildCommit={{.ShortCommit}}).
// "dev"/"unknown" for local/non-release builds. buildCommit disambiguates two
// builds that share a tag (e.g. a re-cut release): the version label alone can't.
var buildVersion = "dev"
var buildCommit = "unknown"
var configFile = flag.String("configFile", "/etc/ttl-aerospike-exporter.yaml", "The yaml config file for the exporter")

var buildInfo = prometheus.NewGaugeVec(
	prometheus.GaugeOpts{
		Namespace: "aerospike_ttl",
		Name:      "build_info",
		Help:      "Build info",
	},
	[]string{"version", "commit"},
)

var scanTimes = prometheus.NewGaugeVec(
	prometheus.GaugeOpts{
		Namespace: "aerospike_ttl",
		Name:      "scan_time_seconds",
		Help:      "Scan times in seconds.",
	},
	[]string{"namespace", "set"},
)

var scanLastUpdated = prometheus.NewGaugeVec(
	prometheus.GaugeOpts{
		Namespace: "aerospike_ttl",
		Name:      "scan_last_updated",
		Help:      "Epoch time that scan last finished.",
	},
	[]string{"namespace", "set"},
)

var defaultTTLGauge = prometheus.NewGaugeVec(
	prometheus.GaugeOpts{
		Namespace: "aerospike_ttl",
		Name:      "default_ttl_seconds",
		Help:      "Namespace default-ttl in seconds as reported by Aerospike (0 = never expire).",
	},
	[]string{"namespace"},
)

// min/max observed TTL gauges expose the lowest and highest record TTL (in raw
// seconds) seen during the most recent scan of a set. Together they bound the
// live TTL range, giving an "age by proxy" signal: how close the youngest and
// oldest-by-expiry records are to expiring. Non-expirable records are excluded.
var minTTLGauge = prometheus.NewGaugeVec(
	prometheus.GaugeOpts{
		Namespace: "aerospike_ttl",
		Name:      "min_ttl_seconds",
		Help:      "Lowest record TTL in seconds observed in the most recent scan of this set.",
	},
	[]string{"namespace", "set"},
)

var maxTTLGauge = prometheus.NewGaugeVec(
	prometheus.GaugeOpts{
		Namespace: "aerospike_ttl",
		Name:      "max_ttl_seconds",
		Help:      "Highest record TTL in seconds observed in the most recent scan of this set.",
	},
	[]string{"namespace", "set"},
)

type conf struct {
	Service serviceConf
	Monitor []monconfOverride
}

type serviceConf struct {
	ListenPort    string `yaml:"listenPort"`
	SkipNodeCheck bool   `yaml:"skipNodeCheck"`
	FrequencySecs int    `yaml:"frequencySecs"`
	Verbose       bool   `yaml:"verbose"`
	Username      string `yaml:"username"`
	Password      string `yaml:"password"`
	AuthMode      string `yaml:"authMode"`
	TLSName       string `yaml:"tlsName"`
	TLSCAFile     string `yaml:"tlsCAFile"`
	TLSCertFile   string `yaml:"tlsCertFile"`
	TLSKeyFile    string `yaml:"tlsKeyFile"`
	AerospikeAddr string `yaml:"aerospikeAddr"`
	AerospikePort int    `yaml:"aerospikePort"`
	// Auto-discovery mode: enumerate namespaces/sets from Aerospike and build
	// TTL histogram config automatically. When false, behavior is unchanged and
	// only the explicit `monitor:` entries are scanned.
	AutoDiscover          bool `yaml:"autoDiscover"`
	DiscoveryIntervalSecs int  `yaml:"discoveryIntervalSecs"`
	DiscoveryBucketCount  int  `yaml:"discoveryBucketCount"`
	// DiscoveryRangePaddingPct extends each fitted TTL range's top edge by this
	// percentage, leaving headroom for the Aerospike ttl histogram to rescale
	// (and live TTLs to drift past the observed max) between discovery passes
	// without spilling into +Inf. 0 = no padding.
	DiscoveryRangePaddingPct int `yaml:"discoveryRangePaddingPct"`
	// DiscoveryOutlierPct sets the minimum percentage of total records a
	// histogram bucket must hold to count as "populated" when fitting the TTL
	// range. Buckets below this threshold are treated as outlier noise and
	// excluded from the min/max range computation, preventing a handful of
	// stray records from blowing out the bucket resolution. 0 = no filtering.
	DiscoveryOutlierPct float64 `yaml:"discoveryOutlierPct"`
	DiscoveryDefaults   monconf `yaml:"discoveryDefaults"`
}

// bucketConfig is the unified histogram bucket specification shared by TTL
// histograms (expiry_count_hist/expiry_bytes_hist) and the size histogram (size_bytes_hist).
// Mode selects the strategy; the other fields supply that strategy's inputs.
// Min/Max/Start/Width are strings so TTL values can carry a d/h/s suffix
// (parsed by bucketConfig.resolve); for size buckets they are numeric strings
// parsed as float64 (raw bytes).
type bucketConfig struct {
	Mode   string   `yaml:"mode"`
	Static []string `yaml:"static,omitempty"`
	Start  string   `yaml:"start,omitempty"`
	Width  string   `yaml:"width,omitempty"`
	Min    string   `yaml:"min,omitempty"`
	Max    string   `yaml:"max,omitempty"`
	Count  int      `yaml:"count,omitempty"`
	// Scale applies only to mode=auto (TTL discovery): "exponential" gives the
	// fitted range geometric spacing (better resolution for skewed TTLs); empty
	// or "linear" keeps evenly-spaced bins. Ignored by static/linear/exponential
	// modes, which spell their spacing out directly.
	Scale string `yaml:"scale,omitempty"`
}

type monconf struct {
	Namespace                 string       `yaml:"namespace"`
	Set                       string       `yaml:"set"`
	Recordcount               int          `yaml:"recordCount,omitempty"`
	ScanPercent               float64      `yaml:"scanPercent,omitempty"`
	ReportCount               int          `yaml:"reportCount,omitempty"`
	ScanTotalTimeout          string       `yaml:"scanTotalTimeout"`
	ScanSocketTimeout         string       `yaml:"scanSocketTimeout"`
	PolicyTotalTimeout        string       `yaml:"policyTotalTimeout"`
	PolicySocketTimeout       string       `yaml:"policySocketTimeout"`
	RecordsPerSecond          int          `yaml:"recordsPerSecond"`
	TTLCountsHistogramEnabled *bool        `yaml:"ttlCountsHistogramEnabled,omitempty"`
	TTLBytesHistogramEnabled  bool         `yaml:"ttlBytesHistogramEnabled,omitempty"`
	SizeHistogramEnabled      bool         `yaml:"sizeHistogramEnabled"`
	TTLBuckets                bucketConfig `yaml:"ttlBuckets"`
	SizeBuckets               bucketConfig `yaml:"sizeBuckets"`
	QuantileTargets           []float64    `yaml:"quantileTargets,omitempty"`
	TTLCountsQuantileTargets  []float64    `yaml:"ttlCountsQuantileTargets,omitempty"`
	SizeQuantileTargets       []float64    `yaml:"sizeQuantileTargets,omitempty"`
	TTLBytesQuantileTargets   []float64    `yaml:"ttlBytesQuantileTargets,omitempty"`
}

// monconfOverride mirrors monconf but with pointer fields for every
// override-eligible knob, so an absent yaml key (nil pointer) is distinguishable
// from a key explicitly set to a zero value. This lets a `monitor:` entry
// override a discovered/default set's config field-by-field. Namespace and Set
// are plain strings because they are the match key, not overridable values.
type monconfOverride struct {
	Namespace                 string        `yaml:"namespace"`
	Set                       string        `yaml:"set"`
	Recordcount               *int          `yaml:"recordCount,omitempty"`
	ScanPercent               *float64      `yaml:"scanPercent,omitempty"`
	ReportCount               *int          `yaml:"reportCount,omitempty"`
	ScanTotalTimeout          *string       `yaml:"scanTotalTimeout,omitempty"`
	ScanSocketTimeout         *string       `yaml:"scanSocketTimeout,omitempty"`
	PolicyTotalTimeout        *string       `yaml:"policyTotalTimeout,omitempty"`
	PolicySocketTimeout       *string       `yaml:"policySocketTimeout,omitempty"`
	RecordsPerSecond          *int          `yaml:"recordsPerSecond,omitempty"`
	TTLCountsHistogramEnabled *bool         `yaml:"ttlCountsHistogramEnabled,omitempty"`
	TTLBytesHistogramEnabled  *bool         `yaml:"ttlBytesHistogramEnabled,omitempty"`
	SizeHistogramEnabled      *bool         `yaml:"sizeHistogramEnabled,omitempty"`
	TTLBuckets                *bucketConfig `yaml:"ttlBuckets,omitempty"`
	SizeBuckets               *bucketConfig `yaml:"sizeBuckets,omitempty"`
	QuantileTargets           *[]float64    `yaml:"quantileTargets,omitempty"`
	TTLCountsQuantileTargets  *[]float64    `yaml:"ttlCountsQuantileTargets,omitempty"`
	SizeQuantileTargets       *[]float64    `yaml:"sizeQuantileTargets,omitempty"`
	TTLBytesQuantileTargets   *[]float64    `yaml:"ttlBytesQuantileTargets,omitempty"`
}

// resolve produces a concrete monconf by starting from base and overwriting only
// the fields the user explicitly set (non-nil pointers). Namespace and Set are
// always taken from the override. In the legacy (non-discovery) path base supplies static defaults.
func (o monconfOverride) resolve(base monconf) monconf {
	m := base
	m.Namespace = o.Namespace
	m.Set = o.Set
	setIfPresent(&m.Recordcount, o.Recordcount)
	setIfPresent(&m.ScanPercent, o.ScanPercent)
	setIfPresent(&m.ReportCount, o.ReportCount)
	setIfPresent(&m.ScanTotalTimeout, o.ScanTotalTimeout)
	setIfPresent(&m.ScanSocketTimeout, o.ScanSocketTimeout)
	setIfPresent(&m.PolicyTotalTimeout, o.PolicyTotalTimeout)
	setIfPresent(&m.PolicySocketTimeout, o.PolicySocketTimeout)
	setIfPresent(&m.RecordsPerSecond, o.RecordsPerSecond)
	if o.TTLCountsHistogramEnabled != nil {
		m.TTLCountsHistogramEnabled = o.TTLCountsHistogramEnabled
	}
	setIfPresent(&m.TTLBytesHistogramEnabled, o.TTLBytesHistogramEnabled)
	setIfPresent(&m.SizeHistogramEnabled, o.SizeHistogramEnabled)
	// Bucket configs replace wholesale (no field-by-field merge within a block):
	// a non-nil override block entirely supplants the default.
	setIfPresent(&m.TTLBuckets, o.TTLBuckets)
	setIfPresent(&m.SizeBuckets, o.SizeBuckets)
	setIfPresent(&m.QuantileTargets, o.QuantileTargets)
	setIfPresent(&m.TTLCountsQuantileTargets, o.TTLCountsQuantileTargets)
	setIfPresent(&m.SizeQuantileTargets, o.SizeQuantileTargets)
	setIfPresent(&m.TTLBytesQuantileTargets, o.TTLBytesQuantileTargets)
	return m
}

// setIfPresent overwrites *dst with *src when src is non-nil — i.e. when the
// user explicitly set that override field. A nil src leaves the base value.
func setIfPresent[T any](dst, src *T) {
	if src != nil {
		*dst = *src
	}
}

func (c *conf) setConf() error {
	yamlFile, err := os.ReadFile(*configFile)
	if err != nil {
		return fmt.Errorf("read %s: %w", *configFile, err)
	}
	dec := yaml.NewDecoder(strings.NewReader(string(yamlFile)))
	dec.KnownFields(true)
	if err := dec.Decode(c); err != nil {
		return fmt.Errorf("Failed to unmarshal configfile %s: %v (if you see an unknown field, check the Migration section in README.md — countsHistogramEnabled→ttlCountsHistogramEnabled, kbyteHistogramEnabled→ttlBytesHistogramEnabled)", *configFile, err)
	}
	return c.validate()
}

func setDefault[T comparable](dst *T, val T) {
	var zero T
	if *dst == zero {
		*dst = val
	}
}

type timeouts struct {
	scanTotal, scanSocket, policyTotal, policySocket time.Duration
}

func (m monconf) timeouts() (timeouts, error) {
	var result timeouts
	for _, field := range []struct {
		name, value string
		target      *time.Duration
	}{
		{"scanTotalTimeout", m.ScanTotalTimeout, &result.scanTotal},
		{"scanSocketTimeout", m.ScanSocketTimeout, &result.scanSocket},
		{"policyTotalTimeout", m.PolicyTotalTimeout, &result.policyTotal},
		{"policySocketTimeout", m.PolicySocketTimeout, &result.policySocket},
	} {
		d, err := time.ParseDuration(field.value)
		if err != nil || d < 0 {
			return timeouts{}, fmt.Errorf("%s must be a non-negative duration, got %q", field.name, field.value)
		}
		*field.target = d
	}
	return result, nil
}

func staticDefaults() monconf {
	return monconf{
		Recordcount:         -1,
		ScanTotalTimeout:    "5m",
		ScanSocketTimeout:   "5m",
		PolicyTotalTimeout:  "5m",
		PolicySocketTimeout: "5m",
	}
}

func (c *conf) setDefaults() {
	s := &c.Service
	setDefault(&s.ListenPort, ":9634")
	setDefault(&s.AerospikeAddr, "127.0.0.1")
	setDefault(&s.AerospikePort, 3000)
	setDefault(&s.FrequencySecs, 300)
	setDefault(&s.DiscoveryIntervalSecs, 10800)
	setDefault(&s.DiscoveryBucketCount, 10)
	d := &s.DiscoveryDefaults
	defaults := staticDefaults()
	setDefault(&d.ScanTotalTimeout, defaults.ScanTotalTimeout)
	setDefault(&d.ScanSocketTimeout, defaults.ScanSocketTimeout)
	setDefault(&d.PolicyTotalTimeout, defaults.PolicyTotalTimeout)
	setDefault(&d.PolicySocketTimeout, defaults.PolicySocketTimeout)
	setDefault(&d.TTLBuckets.Mode, "auto")
}

func (c *conf) validate() error {
	c.setDefaults()
	s := &c.Service
	if s.DiscoveryBucketCount <= 0 || s.DiscoveryRangePaddingPct < 0 || !(s.DiscoveryOutlierPct >= 0 && s.DiscoveryOutlierPct <= 100) {
		return fmt.Errorf("invalid discovery bucket count, range padding or outlier percentage")
	}
	if s.AutoDiscover && s.DiscoveryDefaults.Recordcount == 0 {
		s.DiscoveryDefaults.Recordcount = -1
	}
	if err := s.DiscoveryDefaults.validate(true); err != nil {
		return fmt.Errorf("discoveryDefaults: %w", err)
	}
	base := staticDefaults()
	if s.AutoDiscover {
		base = s.DiscoveryDefaults
	}
	seen := make(map[string]bool, len(c.Monitor))
	for _, o := range c.Monitor {
		key := nsSetKey(o.Namespace, o.Set)
		if seen[key] {
			return fmt.Errorf("duplicate monitor entry %s", key)
		}
		seen[key] = true
		if err := o.resolve(base).validate(s.AutoDiscover); err != nil {
			return fmt.Errorf("monitor entry %s:%s: %w", o.Namespace, o.Set, err)
		}
	}
	return nil
}

func (m monconf) validate(auto bool) error {
	if _, err := m.timeouts(); err != nil {
		return err
	}
	if m.Recordcount < -1 {
		return fmt.Errorf("recordCount must be -1 or nonnegative")
	}
	if m.RecordsPerSecond < 0 || m.RecordsPerSecond > math.MaxInt32 {
		return fmt.Errorf("recordsPerSecond must fit a nonnegative int32")
	}
	if m.ScanPercent != -1 && !(m.ScanPercent >= 0 && m.ScanPercent <= 100) {
		return fmt.Errorf("scanPercent must be -1 or in [0,100]")
	}
	for _, targets := range [][]float64{m.QuantileTargets, m.TTLCountsQuantileTargets, m.SizeQuantileTargets, m.TTLBytesQuantileTargets} {
		for _, q := range targets {
			if !(q > 0 && q < 1) {
				return fmt.Errorf("quantile targets must be in (0,1), got %v", q)
			}
		}
	}
	if !auto && m.TTLBuckets.automatic() {
		return fmt.Errorf("explicit ttlBuckets mode required when autoDiscover is off")
	}
	if m.SizeHistogramEnabled && m.SizeBuckets.Mode == "" {
		return fmt.Errorf("sizeHistogramEnabled requires sizeBuckets")
	}
	if _, _, _, err := m.TTLBuckets.resolve(true); err != nil {
		return fmt.Errorf("ttlBuckets: %w", err)
	}
	if _, _, _, err := m.SizeBuckets.resolve(false); err != nil {
		return fmt.Errorf("sizeBuckets: %w", err)
	}
	return nil
}

// ttlCountsHistEnabled resolves the tri-state *bool: nil (unset) → true (default on).
func ttlCountsHistEnabled(p *bool) bool {
	if p == nil {
		return true
	}
	return *p
}

// registerCoreMetrics registers the process-wide collectors present in both
// discovery and legacy modes; per-set histograms are registered separately.
func registerCoreMetrics() {
	prometheus.MustRegister(scanTimes)
	prometheus.MustRegister(scanLastUpdated)
	prometheus.MustRegister(defaultTTLGauge)
	prometheus.MustRegister(minTTLGauge)
	prometheus.MustRegister(maxTTLGauge)
	prometheus.MustRegister(quantileRefreshTS)
	prometheus.MustRegister(buildInfo)
	buildInfo.WithLabelValues(buildVersion, buildCommit).Set(1)
}

func staticSet(override monconfOverride) effectiveSet {
	cfg := override.resolve(staticDefaults())
	buckets, ttlUnit, modifier, expirable := ttlBucketsFrom(cfg.TTLBuckets, 0, nil, 0, 0, 0, 0)
	es := effectiveSet{
		namespace: cfg.Namespace,
		set:       cfg.Set,
		buckets:   buckets,
		ttlUnit:   ttlUnit,
		modifier:  modifier,
		expirable: expirable,
		cfg:       cfg,
	}
	return es
}
