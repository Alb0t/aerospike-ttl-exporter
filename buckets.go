package main

import (
	"fmt"
	"github.com/prometheus/client_golang/prometheus"
	"math"
	"strconv"
	"strings"
)

// buckets.go resolves histogram bucket boundaries from config. It is shared by
// the discovery path (which can additionally auto-fit TTL buckets to a live
// Aerospike ttl histogram) and the legacy explicit-monitor path, so the two
// modes can never disagree on what a bucketConfig means.

const (
	secondsPerHour = 3600
	secondsPerDay  = 86400
)

// pickUnit chooses a human-friendly display unit for a TTL range based on the
// magnitude of the largest observed TTL (in seconds). It mirrors how an
// operator would pick the d/h/s suffix by hand. Returns the unit label used on
// the ttlUnit metric label and the seconds-per-unit modifier used to convert
// raw expiration seconds before observing.
func pickUnit(maxSec int) (unit string, modifier int) {
	switch {
	case maxSec > 2*secondsPerDay:
		return "days", secondsPerDay
	case maxSec > 2*secondsPerHour:
		return "hours", secondsPerHour
	default:
		return "seconds", 1
	}
}

// populatedRangeSec returns the seconds-range [minSec, maxSec) spanned by the
// populated buckets of an Aerospike ttl histogram, given the per-bucket width.
// ok is false when no bucket holds any records above the threshold.
// outlierPct (0–100) sets the minimum percentage of total records a bucket must
// hold to count as populated; buckets below this are treated as outlier noise.
func populatedRangeSec(bucketWidthSec int, buckets []int64, outlierPct float64) (minSec, maxSec int, ok bool) {
	var minCount int64
	if outlierPct > 0 {
		var total int64
		for _, c := range buckets {
			total += c
		}
		minCount = int64(float64(total) * outlierPct / 100)
	}
	first, last := -1, -1
	for i, c := range buckets {
		if c <= minCount {
			continue
		}
		if first == -1 {
			first = i
		}
		last = i
	}
	if first == -1 {
		return 0, 0, false
	}
	return first * bucketWidthSec, (last + 1) * bucketWidthSec, true
}

// quantizeSec snaps a TTL range to a grid of `quantum` seconds: min floored, max
// ceiled. Quantizing keeps the fitted bucket edges byte-identical across
// discovery passes when the live range drifts by less than one quantum, so the
// histogram collector is not rebuilt — a rebuild would reset its counters and
// relabel `le`, breaking rate()/histogram_quantile across the change. quantum<=0
// disables snapping (raw range passes through).
func quantizeSec(minSec, maxSec, quantum int) (lo, hi int) {
	if quantum <= 0 {
		return minSec, maxSec
	}
	lo = (minSec / quantum) * quantum
	hi = ((maxSec + quantum - 1) / quantum) * quantum // ceil (minSec/maxSec are non-negative)
	if hi <= lo {
		hi = lo + quantum
	}
	return lo, hi
}

// linearOrExp emits the n+1 bucket edges for the fitted range. scale=="exponential"
// uses geometric spacing (better resolution for heavily skewed TTLs); anything
// else is linear. ExponentialBucketsRange needs a positive low edge, so a zero
// start is floored to loFloor; a still-degenerate range falls back to linear.
func linearOrExp(scale string, start, width, top, loFloor float64, n int) []float64 {
	if scale == "exponential" {
		lo := start
		if lo <= 0 {
			lo = loFloor
		}
		if lo > 0 && top > lo {
			return prometheus.ExponentialBucketsRange(lo, top, n+1)
		}
	}
	return prometheus.LinearBuckets(start, width, n+1)
}

// fitBuckets builds a set of TTL histogram bucket boundaries (expressed in the
// chosen display unit) for a set, from its observed ttl histogram. The range is
// fit to the lowest/highest populated buckets, then quantized to whole display
// units for cross-pass edge stability. When no bucket is populated it falls back
// to 0..defaultTTL; when defaultTTL is also zero the set is treated as
// non-expirable (expirable=false, nil buckets). n is the number of bins; the
// returned slice has n+1 edges spanning [minSec, maxSec] inclusive (top edge ==
// maxSec). paddingPct extends maxSec by that percentage to leave headroom above
// the observed max: Aerospike's ttl histogram rescales dynamically, so live
// record TTLs can drift past the fitted top edge between discovery passes; the
// padding keeps that drift out of +Inf. scale picks linear (default) or
// exponential spacing.
func fitBuckets(bucketWidthSec int, buckets []int64, defaultTTL, n, paddingPct int, scale string, outlierPct float64) (bucketFloats []float64, unit string, modifier int, expirable bool) {
	minSec, maxSec, ok := populatedRangeSec(bucketWidthSec, buckets, outlierPct)
	if !ok {
		if defaultTTL <= 0 {
			return nil, "", 0, false
		}
		minSec, maxSec = 0, defaultTTL
	}
	maxSec += maxSec * paddingPct / 100

	unit, modifier = pickUnit(maxSec)
	// Snap to whole display units so sub-unit drift doesn't churn the collector.
	minSec, maxSec = quantizeSec(minSec, maxSec, modifier)
	start := float64(minSec) / float64(modifier)
	top := float64(maxSec) / float64(modifier)
	// n+1 edges so the bins SPAN [minSec, maxSec] inclusive: top edge == maxSec.
	// Emitting only n edges leaves the top edge one width short of maxSec, so the
	// (maxSec-width, maxSec] slice — where the densest TTLs sit — falls into +Inf.
	width := (top - start) / float64(n)
	loFloor := float64(bucketWidthSec) / float64(modifier)
	return linearOrExp(scale, start, width, top, loFloor, n), unit, modifier, true
}

func (b bucketConfig) automatic() bool { return b.Mode == "" || b.Mode == "auto" }

// Resolve and validate exact generated edges before any collector can see them.
func (b bucketConfig) resolve(ttl bool) ([]float64, string, int, error) {
	if b.Scale != "" && b.Scale != "linear" && b.Scale != "exponential" {
		return nil, "", 0, fmt.Errorf("unknown scale %q", b.Scale)
	}
	if b.Scale != "" && (!ttl || !b.automatic()) {
		return nil, "", 0, fmt.Errorf("scale only applies to mode=auto")
	}
	if b.automatic() {
		if !ttl && b.Mode == "auto" {
			return nil, "", 0, fmt.Errorf("auto requires TTL buckets")
		}
		return nil, "", 0, nil
	}
	var raw []string
	switch b.Mode {
	case "static":
		raw = b.Static
	case "linear":
		raw = []string{b.Start, b.Width}
	case "exponential":
		raw = []string{b.Min, b.Max}
	default:
		return nil, "", 0, fmt.Errorf("unknown mode %q", b.Mode)
	}
	if len(raw) == 0 || raw[0] == "" {
		return nil, "", 0, fmt.Errorf("missing bucket boundary")
	}
	var suffix, unit string
	mod := 1
	if ttl {
		suffix = raw[0][len(raw[0])-1:]
		switch suffix {
		case "s":
			unit = "seconds"
		case "h":
			unit, mod = "hours", secondsPerHour
		case "d":
			unit, mod = "days", secondsPerDay
		default:
			return nil, "", 0, fmt.Errorf("expected s, h or d suffix")
		}
	}
	vals := make([]float64, len(raw))
	for i, v := range raw {
		number, ok := strings.CutSuffix(v, suffix)
		x, err := strconv.ParseFloat(number, 64)
		if !ok || err != nil || math.IsNaN(x) || math.IsInf(x, 0) || x < 0 {
			return nil, "", 0, fmt.Errorf("invalid boundary %q (expected finite nonnegative value with suffix %q)", v, suffix)
		}
		vals[i] = x
	}
	switch b.Mode {
	case "linear":
		if b.Count <= 0 || vals[1] <= 0 {
			return nil, "", 0, fmt.Errorf("linear requires positive count and width")
		}
		vals = prometheus.LinearBuckets(vals[0], vals[1], b.Count)
	case "exponential":
		if b.Count < 2 || vals[0] <= 0 || vals[1] <= vals[0] {
			return nil, "", 0, fmt.Errorf("exponential requires count >= 2 and 0 < min < max")
		}
		vals = prometheus.ExponentialBucketsRange(vals[0], vals[1], b.Count)
	}
	for i, v := range vals {
		if math.IsInf(v, 0) || math.IsNaN(v) || (i > 0 && v <= vals[i-1]) {
			return nil, "", 0, fmt.Errorf("bucket boundaries must be finite and strictly increasing")
		}
	}
	return vals, unit, mod, nil
}

// Explicit buckets have already passed monconf.validate at startup.
func ttlBucketsFrom(b bucketConfig, bucketWidthSec int, histBuckets []int64, defaultTTL, n, paddingPct int, outlierPct float64) ([]float64, string, int, bool) {
	if b.automatic() {
		return fitBuckets(bucketWidthSec, histBuckets, defaultTTL, n, paddingPct, b.Scale, outlierPct)
	}
	vals, unit, mod, _ := b.resolve(true)
	return vals, unit, mod, true
}

func sizeBucketsFrom(b bucketConfig) []float64 {
	vals, _, _, _ := b.resolve(false)
	return vals
}
