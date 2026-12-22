# aerospike-ttl-exporter

A Prometheus exporter that scans Aerospike record TTLs and sizes, exporting them as histograms with configurable bucket boundaries.

## The problem

TTL (time-to-live) on a record dictates when it expires. If you store data until eviction, you need to measure the lowest bucket and trends of these TTLs over time.

Aerospike's built-in histogram dumps export 100 fixed-count buckets whose boundaries depend on the local min/max, so:

- Accuracy varies wildly between nodes.
- Bucket boundaries don't align across servers, forcing lossy re-bucketing in Grafana.
- Only record counts are available — no size distribution across TTL ranges.

## Solution

A custom exporter that samples records on each server on a schedule and exports TTL and size histograms to Prometheus with operator-controlled (or auto-fitted) bucket boundaries.

## Example queries

### How large are the records in the fresh TTL range?
```promql
# Scenario: default-ttl=33d
histogram_quantile(0.50, sum(rate(aerospike_ttl_expiry_bytes_hist_bucket{namespace="myns"}[$__rate_interval])) by (le))
# Query result: 28.6
# Interpreted: 50% of the data has been written in the last (33-28.6) 4.4 days

# Exact equivalent (per set, no bucket interpolation):
aerospike_ttl_expiry_bytes_quantiles{namespace="myns",set="myset",quantile="0.5"}
```

### How many records are in the fresh TTL range?
```promql
# Scenario: default-ttl=33d
histogram_quantile(0.50, sum(rate(aerospike_ttl_expiry_count_hist_bucket{namespace="myns"}[$__rate_interval])) by (le))
# Query result: 22.1
# Interpreted: 50% of the data has been written in the last (33-22.1) 10.9 days

# Exact equivalent (per set):
aerospike_ttl_expiry_count_quantiles{namespace="myns",set="myset",quantile="0.5"}
```

### What percentage of records will expire in a week?
```promql
sum(rate(aerospike_ttl_expiry_count_hist_bucket{namespace="myns",le="7",ttlUnit="days"}[$__rate_interval]))*100
/
sum(rate(aerospike_ttl_expiry_count_hist_bucket{namespace="myns",le="+Inf"}[$__rate_interval]))
# Result: 13.1
```

### What percentage of data (by size) will expire in a week?
```promql
sum(rate(aerospike_ttl_expiry_bytes_hist_bucket{namespace="myns",le="7",ttlUnit="days"}[$__rate_interval]))*100
/
sum(rate(aerospike_ttl_expiry_bytes_hist_bucket{namespace="myns",le="+Inf"}[$__rate_interval]))
# Result: 1.4
```

### What's the exact p99 record size? (no histogram bucket rounding)
```promql
aerospike_ttl_size_bytes_quantiles{namespace="myns",quantile="0.99"}
# Result: 204
# Interpreted: 99% of records are ≤204 bytes — exact, not histogram-interpolated
```

### Conclusions: an abnormal distribution where the largest records are updated more often.

### How will my evict-void-time change if I evict 10% of my data earlier?

Useful when you're already evicting and need to forecast changes like:
- Records will become 10% larger
- You will lose 10% of capacity
- You will reduce your HWM by 10% (e.g. 50% to 45%)

```promql
# Exact: the TTL below which the earliest-expiring 10% of your BYTES sit.
# Evicting 10% of data by size moves the evict-void-time to (roughly) this TTL.
aerospike_ttl_expiry_bytes_quantiles{namespace="myns",set="myset",quantile="0.1"}
# Result: 26.2

# Histogram (interpolated, aggregatable across sets):
histogram_quantile(0.10,
    sum(
        rate(
            aerospike_ttl_expiry_bytes_hist_bucket{namespace="myns"}
            [$__rate_interval]
        )
    ) by (le)
)
```

### Quantiles vs histograms: which to query?

Same three distributions are exported both ways. Quantile summaries are **exact**
(computed from the full scan dataset, no bucket interpolation) but only at the
configured targets and only per set. Histograms are interpolated but let you pick
any quantile at query time, aggregate across sets/nodes with `sum by (le)`, and
compute "% below X" style ratios. Use quantiles for precise per-set answers,
histograms for fleet rollups and arbitrary cut-points.

## Metrics reference

All metrics are in the `aerospike_ttl_` namespace.

Each per-set distribution comes in two flavors sharing one naming scheme —
`expiry_count_*` (TTL by record count), `expiry_bytes_*` (TTL weighted by record
bytes), `size_bytes_*` (record size):

### Per-set histograms

| Metric | Labels | Description |
|--------|--------|-------------|
| `expiry_count_hist` | `namespace`, `set`, `ttlUnit` | Records per TTL bucket. Disable with `ttlCountsHistogramEnabled: false`. |
| `expiry_bytes_hist` | `namespace`, `set`, `ttlUnit` | Bytes per TTL bucket, size-weighted. Requires `ttlBytesHistogramEnabled: true`. |
| `size_bytes_hist` | `namespace`, `set` | Record size distribution in raw bytes. Requires `sizeHistogramEnabled: true`. Uses `sizeBuckets` config. |

### Per-set quantile summaries

| Metric | Type | Labels | Description |
|--------|------|--------|-------------|
| `expiry_count_quantiles` | Summary | `namespace`, `set`, `ttlUnit`, `quantile` | Exact quantile summary of record TTLs from the most recent complete scan (in display units). Configure with `ttlCountsQuantileTargets`. |
| `expiry_bytes_quantiles` | Summary | `namespace`, `set`, `ttlUnit`, `quantile` | Exact quantile summary of record TTLs weighted by record size (bytes). Configure with `ttlBytesQuantileTargets`. |
| `size_bytes_quantiles` | Summary | `namespace`, `set`, `quantile` | Exact quantile summary of record sizes (bytes) from the most recent complete scan. Configure with `sizeQuantileTargets`. |
| `quantile_last_refresh_success_ts` | Gauge | `namespace`, `set` | Unix epoch when quantile summaries were last successfully computed. Use to detect stale data. |

**`expiry_count_*` vs `expiry_bytes_*`:** same TTL distribution, different weighting. `expiry_count_quantiles{quantile="0.5"}` is the TTL below which half the **records** sit; `expiry_bytes_quantiles{quantile="0.5"}` is the TTL below which half the **bytes** sit. They diverge whenever record size correlates with age — e.g. if large records are rewritten (re-TTL'd) more often, the byte-weighted p50 sits higher than the count-weighted p50. Use count for "how many records expire", bytes for capacity questions ("how much space frees up", evict-void-time forecasting).

Quantiles are exact for the sampled records. Scrapes continue serving the last successful summaries while the next scan runs and sorts its samples. Failed scans leave those summaries intact. By default the exporter publishes p20/p50/p90/p99 for all three dimensions.

Raw samples belong to a single active scan. When all dimensions are enabled, budget 32 bytes of sample data per expiring record plus slice growth and garbage collection overhead. Completed sets retain only summary results. Use `recordCount` to cap memory on large sets, or disable unused dimensions.

Each dimension can be configured independently via `ttlCountsQuantileTargets`, `sizeQuantileTargets`, and `ttlBytesQuantileTargets`. The blanket `quantileTargets` sets the default for any dimension without its own list. Set a per-dimension list to `[]` to disable that dimension, or `quantileTargets: []` to disable all three at once.

### Per-set gauges

| Metric | Labels | Description |
|--------|--------|-------------|
| `scan_time_seconds` | `namespace`, `set` | Wall-clock seconds the most recent scan took. |
| `scan_last_updated` | `namespace`, `set` | Unix epoch when the most recent scan finished. |
| `min_ttl_seconds` | `namespace`, `set` | Lowest record TTL (seconds) observed in the most recent scan. Absent when the last successful scan found no expirable records. |
| `max_ttl_seconds` | `namespace`, `set` | Highest record TTL (seconds) observed in the most recent scan. Absent when the last successful scan found no expirable records. |

### Per-namespace gauges

| Metric | Labels | Description |
|--------|--------|-------------|
| `default_ttl_seconds` | `namespace` | Namespace `default-ttl` as reported by Aerospike (`0` = never expire). Discovery mode only. |

### Global

| Metric | Labels | Description |
|--------|--------|-------------|
| `build_info` | `version`, `commit` | Always `1`. `version` carries the release tag (or `dev`); `commit` carries the short git commit (or `unknown`). |

### Example output

```
aerospike_ttl_build_info{commit="unknown",version="dev"} 1
aerospike_ttl_default_ttl_seconds{namespace="test"} 0
aerospike_ttl_min_ttl_seconds{namespace="test",set="myset"} 86374
aerospike_ttl_max_ttl_seconds{namespace="test",set="myset"} 86374
aerospike_ttl_expiry_count_hist_bucket{namespace="test",set="myset",ttlUnit="hours",le="23.76"} 0
aerospike_ttl_expiry_count_hist_bucket{namespace="test",set="myset",ttlUnit="hours",le="24.384"} 200
aerospike_ttl_expiry_count_hist_bucket{namespace="test",set="myset",ttlUnit="hours",le="+Inf"} 200
aerospike_ttl_expiry_count_hist_sum{namespace="test",set="myset",ttlUnit="hours"} 4799.083333333327
aerospike_ttl_expiry_count_hist_count{namespace="test",set="myset",ttlUnit="hours"} 200
aerospike_ttl_expiry_bytes_hist_bucket{namespace="test",set="myset",ttlUnit="hours",le="23.76"} 0
aerospike_ttl_expiry_bytes_hist_bucket{namespace="test",set="myset",ttlUnit="hours",le="24.384"} 16320
aerospike_ttl_expiry_bytes_hist_bucket{namespace="test",set="myset",ttlUnit="hours",le="+Inf"} 16320
aerospike_ttl_expiry_bytes_hist_sum{namespace="test",set="myset",ttlUnit="hours"} 391605.2
aerospike_ttl_expiry_bytes_hist_count{namespace="test",set="myset",ttlUnit="hours"} 16320
aerospike_ttl_size_bytes_hist_bucket{namespace="test",set="myset",le="34.56227054460177"} 0
aerospike_ttl_size_bytes_hist_bucket{namespace="test",set="myset",le="203.19049958682461"} 200
aerospike_ttl_size_bytes_hist_bucket{namespace="test",set="myset",le="+Inf"} 200
aerospike_ttl_size_bytes_hist_sum{namespace="test",set="myset"} 16320
aerospike_ttl_size_bytes_hist_count{namespace="test",set="myset"} 200
aerospike_ttl_expiry_count_quantiles{namespace="test",set="myset",ttlUnit="hours",quantile="0.2"} 23.99
aerospike_ttl_expiry_count_quantiles{namespace="test",set="myset",ttlUnit="hours",quantile="0.5"} 23.997
aerospike_ttl_expiry_count_quantiles{namespace="test",set="myset",ttlUnit="hours",quantile="0.9"} 23.997
aerospike_ttl_expiry_count_quantiles{namespace="test",set="myset",ttlUnit="hours",quantile="0.99"} 23.997
aerospike_ttl_expiry_count_quantiles_sum{namespace="test",set="myset",ttlUnit="hours"} 4799.08
aerospike_ttl_expiry_count_quantiles_count{namespace="test",set="myset",ttlUnit="hours"} 200
aerospike_ttl_expiry_bytes_quantiles{namespace="test",set="myset",ttlUnit="hours",quantile="0.2"} 23.99
aerospike_ttl_expiry_bytes_quantiles{namespace="test",set="myset",ttlUnit="hours",quantile="0.5"} 23.997
aerospike_ttl_expiry_bytes_quantiles{namespace="test",set="myset",ttlUnit="hours",quantile="0.9"} 23.997
aerospike_ttl_expiry_bytes_quantiles{namespace="test",set="myset",ttlUnit="hours",quantile="0.99"} 23.997
aerospike_ttl_expiry_bytes_quantiles_sum{namespace="test",set="myset",ttlUnit="hours"} 16320
aerospike_ttl_expiry_bytes_quantiles_count{namespace="test",set="myset",ttlUnit="hours"} 200
aerospike_ttl_size_bytes_quantiles{namespace="test",set="myset",quantile="0.2"} 81
aerospike_ttl_size_bytes_quantiles{namespace="test",set="myset",quantile="0.5"} 81
aerospike_ttl_size_bytes_quantiles{namespace="test",set="myset",quantile="0.9"} 82
aerospike_ttl_size_bytes_quantiles{namespace="test",set="myset",quantile="0.99"} 82
aerospike_ttl_size_bytes_quantiles_sum{namespace="test",set="myset"} 16320
aerospike_ttl_size_bytes_quantiles_count{namespace="test",set="myset"} 200
aerospike_ttl_quantile_last_refresh_success_ts{namespace="test",set="myset"} 1.782252482e+09
aerospike_ttl_scan_last_updated{namespace="test",set="myset"} 1.782252482e+09
aerospike_ttl_scan_time_seconds{namespace="test",set="myset"} 0
```

## Usage

```
Usage of ./aerospike-ttl-exporter:
  -configFile string
    Path to the config file for the exporter. (Default: "/etc/ttl-aerospike-exporter.yaml")
```

1. Grab a release from https://github.com/Alb0t/aerospike-ttl-exporter/releases
2. Create a config file. Start from a ready-to-edit example:
   - [`examples/minimal.yaml`](examples/minimal.yaml) — **start here.** Bare minimum: `autoDiscover: true` and nothing else. Built-in defaults handle the rest.
   - [`examples/autodiscover.yaml`](examples/autodiscover.yaml) — auto-discovery with tuned scan/perf settings (custom timeouts, throttle, etc).
   - [`examples/autodiscover-with-override.yaml`](examples/autodiscover-with-override.yaml) — **kitchen sink.** Every field shown, plus per-set `monitor:` overrides (exponential scale on one set, pinned static buckets on another).
   - [`examples/manual.yaml`](examples/manual.yaml) — `autoDiscover: false`; you list sets and bucket boundaries explicitly.

   `conf.yaml` is the fully-commented reference for every field.
3. Run the binary: `./aerospike-ttl-exporter -configFile /path/to/conf.yaml`

The config file is YAML and parsed **strictly**: an unknown or misspelled key is a fatal startup error (this catches configs still using pre-rename keys — see Migration below).

Most operational fields have sensible built-in defaults — see the table below. A minimal config can be as short as `service: {autoDiscover: true}` (see [`examples/minimal.yaml`](examples/minimal.yaml)). Fields without defaults (e.g. `sizeHistogramEnabled`, `ttlBytesHistogramEnabled`, `recordsPerSecond`, `scanPercent`) must be set explicitly when needed.

| Field | Default | Notes |
|-------|---------|-------|
| `listenPort` | `:9634` | |
| `aerospikeAddr` | `127.0.0.1` | |
| `aerospikePort` | `3000` | |
| `frequencySecs` | `300` | 5 minutes |
| `discoveryIntervalSecs` | `10800` | 3 hours by default |
| `discoveryBucketCount` | `10` | |
| `scanTotalTimeout` | `5m` | Static and discovery modes |
| `scanSocketTimeout` | `5m` | Static and discovery modes |
| `policyTotalTimeout` | `5m` | Static and discovery modes |
| `policySocketTimeout` | `5m` | Static and discovery modes |
| `ttlBuckets.mode` | `auto` | Discovery defaults only |
| `ttlCountsHistogramEnabled` | `true` | |
| `quantileTargets` | `[0.20, 0.50, 0.90, 0.99]` | Blanket default for all quantile dimensions |
| `recordCount` | `-1` (no cap) | 0 also means no cap |

## Operating modes

### Legacy mode (`autoDiscover: false`)

List every namespace/set and its TTL bucket boundaries explicitly under `monitor:`. Only those entries are scanned.

### Auto-discovery mode (`autoDiscover: true`)

The exporter asks Aerospike which namespaces and sets exist, reads each set's TTL distribution, and builds histogram bucket configuration automatically.

**How it works:**

1. Enumerates namespaces (`namespaces` info command) and the sets in each (`sets/<ns>`).
2. For each namespace, checks for set-less records (the "null set") by comparing namespace total objects to the sum of per-set objects. If set-less records exist, a synthetic null-set entry is added (scanned with a server-side filter to count only set-less records).
3. Reads each namespace's `default-ttl` and, only for automatically fitted buckets, the set's TTL histogram (`histogram:namespace=<ns>;set=<set>;type=ttl`).
4. Fits histogram buckets to the observed min/max populated TTL (buckets holding less than `discoveryOutlierPct` percent of the set's records are ignored as outlier noise). `discoveryBucketCount` sets the number of bins; `n+1` edges span `[minTTL, maxTTL]` inclusive so the densest top TTLs land in a real bucket, not `+Inf`. Spacing is **linear** by default; set `ttlBuckets.scale: exponential` (auto mode only) for geometric spacing when TTLs are heavily skewed.
5. `discoveryRangePaddingPct` extends each fitted top edge by that percentage. Aerospike's TTL histogram rescales dynamically, so between discovery passes the live max TTL can drift above the observed max and spill into `+Inf`; padding leaves headroom. Pair with a short `discoveryIntervalSecs` to re-fit before drift grows large.
6. Picks the display unit from the magnitude of the observed max TTL: `>2d → days`, `>2h → hours`, else `seconds`, then **quantizes** the fitted range to whole display units. Sub-unit drift between passes leaves the edges byte-identical, so the collector signature is unchanged and no resetting rebuild happens.

**Scheduling:** Discovery runs on its own interval (`discoveryIntervalSecs`, defaults to three hours) independent of the scan cadence. It runs once synchronously at startup so metrics are populated before the first scan, then periodically. Only unregisters/re-registers collectors when the computed bucket signature actually changes — no churn when the distribution is stable.

**Resilience:** Each info command retries with exponential backoff (500ms → 4s) for up to 30 seconds. If any call fails after the retry window, the entire discovery pass is skipped and the previous registry is kept — a transient blip won't prune healthy sets. Namespace and set counts can disagree during concurrent writes. Before adding or removing a setless series, discovery confirms local membership with a filtered metadata scan limited to one match and a one-second timeout. It also probes on count errors. A failed probe preserves previous membership and allows named sets to proceed. Incomplete passes retry after one second with exponential backoff capped at the smaller of 30 seconds and the discovery interval. The initial scan starts after the first successful pass.

**Set names** use the same representation in monitor entries and Prometheus labels. `NULLSET` selects setless records. To reference a real set named `NULLSET`, use `~NULLSET`. For names consisting of leading tildes followed by `NULLSET`, add one more tilde. Other names are unchanged. A static monitor with YAML `set: null` scans the whole namespace.

**Pruning:** Sets that no longer exist on the Aerospike node are dropped from the registry, and their gauge series (`min_ttl_seconds`, `max_ttl_seconds`, `scan_time_seconds`, `scan_last_updated`) are deleted. The per-namespace `default_ttl_seconds` gauge is deleted once no sets survive in that namespace.

**Overrides:** `monitor:` entries whose `namespace` + `set` match a discovered set override the discovered/default config **field-by-field**. Only fields explicitly set in the entry replace the default; everything else stays discovered. Bucket config blocks (`ttlBuckets`, `sizeBuckets`) replace wholesale when overridden (no field-by-field merge within a block).

**Never-expire sets:** A set with `default-ttl=0` and an empty TTL histogram is treated as non-expirable — its TTL histograms (`expiry_count_hist`, `expiry_bytes_hist`) are skipped, but `size_bytes_hist` is still registered if enabled. Note: to track the *count* of never-expiring records, Aerospike's own exporter already provides `aerospike_namespace_non_expirable_objects` — this exporter doesn't duplicate it.

When `autoDiscover` is `false` the exporter behaves exactly as before and only scans the explicit `monitor:` entries.

## Bucket configuration

TTL histograms (`expiry_count_hist`, `expiry_bytes_hist`) and the size histogram (`size_bytes_hist`) share one unified bucket schema. Each set (or `discoveryDefaults`, or a `monitor:` override) carries up to two blocks:

- `ttlBuckets` — boundaries for the TTL histograms. Values may carry an `s`/`h`/`d` suffix; the suffix sets the `ttlUnit` label and the seconds divisor.
- `sizeBuckets` — boundaries for the record-size histogram, in raw bytes.

Both use the same `mode`-driven shape:

| Mode | Fields | Meaning |
|------|--------|---------|
| `static` | `static: [...]` | Explicit list of bucket boundaries. |
| `linear` | `start`, `width`, `count` | `prometheus.LinearBuckets(start, width, count)` |
| `exponential` | `min`, `max`, `count` | `prometheus.ExponentialBucketsRange(min, max, count)` |
| `auto` | `scale` (opt) | **ttlBuckets only.** Discovery fits buckets to the live TTL histogram (range quantized to whole display units for cross-pass stability). `scale: linear` (default) or `exponential`. Fatal if used on `sizeBuckets`. |

### Examples

```yaml
ttlBuckets:
  mode: static
  static: [1d, 3d, 5d, 7d, 14d]

ttlBuckets:
  mode: linear
  start: 180d
  width: 10d
  count: 10

sizeBuckets:
  mode: exponential
  min: 1
  max: 8389000
  count: 10
```

### Validation

Config is validated on load. Fatal startup errors for:

- Duplicate monitor entries for the same namespace and set
- Negative discovery bucket counts or padding, or outlier percentages outside 0–100
- Non-finite, negative, duplicate or descending bucket boundaries
- Invalid scan percentages (allowed values are -1 or 0–100), record caps below -1, or rates outside the nonnegative signed 32-bit range
- `mode: auto` on `sizeBuckets`
- `mode: static` with empty list
- `mode: linear` missing `start`, `width`, or `count <= 0`
- `mode: exponential` with `min <= 0`, `max <= min`, or `count < 2`
- `sizeHistogramEnabled: true` without a `sizeBuckets` mode
- `autoDiscover: false` with any `monitor:` entry missing an explicit `ttlBuckets` mode (or using `auto`/empty)
- `quantileTargets`, `ttlCountsQuantileTargets`, `sizeQuantileTargets`, or `ttlBytesQuantileTargets` with values outside `(0, 1)`

## Configuration reference

See `conf.yaml` for a fully commented example, or the ready-to-edit configs in [`examples/`](examples/).

### `service:` block

| Key | Type | Description |
|-----|------|-------------|
| `listenPort` | string | Address to bind the `/metrics` HTTP endpoint (e.g. `:9634`). |
| `aerospikeAddr` | string | Aerospike host to connect to. |
| `aerospikePort` | int | Aerospike port. |
| `skipNodeCheck` | bool | Skip local-node verification. **Dangerous in production** — disables the guard ensuring scans only hit the co-located node. |
| `frequencySecs` | int | Seconds between scan cycles. Scans do not overlap; if a cycle is still running when the next fires, it is skipped. |
| `verbose` | bool | Enable debug-level logging. |
| `username` | string | Aerospike username (omit if auth not enabled). |
| `password` | string | Aerospike password (only considered if `username` is set). |
| `authMode` | string | Set to `pki` for client certificate authentication. Omit for the existing username/password or unauthenticated connection. |
| `tlsName` | string | Server certificate name for the seed node. Required for `pki`. |
| `tlsCAFile` | string | Path to the PEM CA bundle used to verify server certificates. Required for `pki`. |
| `tlsCertFile` | string | Path to the PEM client certificate chain. Required for `pki`. |
| `tlsKeyFile` | string | Path to the PEM client private key. Required for `pki`. |
| `autoDiscover` | bool | Enable auto-discovery mode. |
| `discoveryIntervalSecs` | int | Seconds between discovery/re-fit passes. Defaults to `frequencySecs` if unset or `<= 0`. |
| `discoveryBucketCount` | int | Number of linear TTL bins per discovered set. |
| `discoveryRangePaddingPct` | int | Percentage to extend each fitted range's top edge for headroom. `0` = none. |
| `discoveryOutlierPct` | float | Minimum percentage of a set's total records a live-histogram bucket must hold to count as populated when fitting the TTL range. Buckets below the threshold are treated as outlier noise and excluded from the min/max fit, so a handful of stray records can't blow out the bucket resolution. `0` = no filtering. |
| `discoveryDefaults` | monconf | Base scan/perf/feature settings applied to every discovered set (same shape as a `monitor:` entry, minus `namespace`/`set`). |

For PKI, use the database TLS service port as `aerospikePort` and omit `username` and `password`. The server maps the client certificate CN to an Aerospike user. The client uses the server's advertised TLS endpoints for cluster peers. Auto-discovery and scans share this client. Restart the exporter after rotating the client certificate or CA bundle so active connections pick up the new files.

### `monitor:` entries

Each entry targets one namespace/set. In auto-discovery mode they act as per-set overrides (field-by-field). In legacy mode they are the only sets scanned.

| Key | Type | Description |
|-----|------|-------------|
| `namespace` | string | Aerospike namespace. |
| `set` | string | Set name. Use `null` for namespace-level scan (all records including null set). |
| `recordCount` | int | Limit records inspected per scan, including permanent records. `-1` or `0` = no cap. |
| `scanPercent` | float | Percentage of local primary records to scan. `0` or `-1` disables sampling. The smaller of the sample and `recordCount` limits both the SDK request and client processing. |
| `reportCount` | int | Log progress every N inspected records (when `verbose: true`). |
| `scanTotalTimeout` | string | Go duration (e.g. `20m`, `1h30s`). Total scan timeout. |
| `scanSocketTimeout` | string | Per-socket timeout. |
| `policyTotalTimeout` | string | Policy total timeout (for metadata reads). |
| `policySocketTimeout` | string | Policy socket timeout. |
| `recordsPerSecond` | int | Server-side RPS throttle. `0` = unlimited. |
| `ttlCountsHistogramEnabled` | bool | Enable `expiry_count_hist` (TTL-by-counts histogram). Default: `true`. Set to `false` to disable. |
| `ttlBytesHistogramEnabled` | bool | Enable `expiry_bytes_hist` (size-weighted TTL histogram). Bucket counts represent total bytes per TTL bucket, O(1) per record. |
| `sizeHistogramEnabled` | bool | Enable `size_bytes_hist` (record-size distribution). |
| `ttlBuckets` | bucketConfig | TTL histogram bucket config (see Bucket configuration). |
| `sizeBuckets` | bucketConfig | Size histogram bucket config (see Bucket configuration). |
| `quantileTargets` | []float64 | Blanket quantile targets applied to all three quantile dimensions unless overridden per-dimension. Values in `(0, 1)`. Default: `[0.20, 0.50, 0.90, 0.99]`. Set to `[]` to disable all quantile summaries. |
| `ttlCountsQuantileTargets` | []float64 | Quantile targets for TTL-by-counts summaries. Overrides `quantileTargets` for this dimension. Set to `[]` to disable. |
| `sizeQuantileTargets` | []float64 | Quantile targets for record-size summaries. Overrides `quantileTargets` for this dimension. Set to `[]` to disable. |
| `ttlBytesQuantileTargets` | []float64 | Quantile targets for TTL-weighted-by-bytes summaries. Overrides `quantileTargets` for this dimension. Set to `[]` to disable. |

Percentage sampling estimates a set's local primary records by dividing local
objects by the effective replication factor. For setless records, it subtracts
named-set objects first. A static whole-namespace scan uses the primary count
directly. Fractional sample sizes round down with a minimum of one. Missing
or inconsistent counters fail that scan. Estimates can vary with partition
ownership and concurrent updates.

## Debug logging

When `verbose: true`, the exporter logs each set's resolved config and scan lifecycle. In auto-discovery mode it also logs the fitted buckets per set:

```
level=info msg="Discovery: myns:myset — 11 buckets [50.4..67.5] days (default-ttl=604800s)"
level=info msg="Discovery: reconciled 33 set(s) across 2 namespace(s)"
level=info msg="Begin scan/inspection." namespace=myns set=myset
level=info msg="Scan complete." namespace=myns set=myset total(records exported)=42 totalInspected=42
```

## Read-only guarantee

The exporter reads record size with a metadata-only `Operate`. It sets
`ReadTouchTTLPercent = -1` so even a namespace configured to refresh TTLs
on reads leaves the expiration unchanged. `TTLDontUpdate` alone applies to
writes. A read touch can extend a TTL without changing the record generation.

`just e2e` checks an aged record with server-side read touch enabled at 100%.
It checks that the exporter leaves the TTL unchanged or decreasing, then
verifies that the same metadata operation using server defaults resets the TTL.

`scripts/gen-stability-test.sh` separately checks record generations. It spins up an ephemeral enterprise-edition Aerospike in Docker (single-node, no license needed), seeds 10 canary records with a positive TTL, runs the real exporter binary with all histogram types enabled (`expiry_count_hist`, `expiry_bytes_hist`, `size_bytes_hist`), then:

1. Scrapes `/metrics` and asserts every histogram has `>= 10` observations (for `expiry_bytes_hist`, whose `_count` is total bytes, 10 canaries trivially clear this) — the exporter must actually produce histograms for the gen check to be meaningful.
2. Re-reads `gen` for all 10 canaries. Any change = exporter wrote (FAIL).
3. Runs a negative control: deliberately writes a canary and confirms the gen comparison detects it, confirming that generation changes are detectable.

## Testing

```bash
just test        # unit tests: bucket resolvers, gauges, discovery, config decode
just e2e         # metric correctness, discovery, recovery and shutdown
just stress      # load, scrape latency, active shutdown and metadata timeout
just gen-check   # e2e read-only proof (requires curl)
just coverage    # unit and live suites with combined statement coverage
```

All recipes run Go in Docker and share module and build caches in Docker volumes.
`just test` checks formatting and runs the unit tests. The integration recipes create
disposable Aerospike instances and remove them on exit.

`just e2e` checks histogram buckets, byte weighting, medians, TTL gauges and
non-expiring records against the first complete static scan. Discovery tests
cover two namespaces, per-set overrides, disabled metrics, live set creation and removal of the last setless record.
The Docker harness builds the exporter with the Go race detector and an
E2E-only logging hook. It pauses a scan after ten records to remove the last
setless records during discovery, then interrupts another active scan with
a cold database restart that clears the old set metadata. The test checks that the
same exporter keeps serving the last successful results during the outage,
drops vanished sets and scans new records after recovery. It also checks clean
shutdown on SIGINT and SIGTERM. `just gen-check` independently runs the
read-only safety test described above.

The second part of `just e2e` runs `bash scripts/e2e/parity.sh`. It generates
short-lived certificates inside Docker, scans an Enterprise server as a read-only
PKI user and verifies rejection of a CA-signed identity with no database account.
A two-node Community Edition cluster checks local-node selection from a remote
seed, 25% sampling, record caps, throttling and scan timeout behavior. Replication
factor one makes each node's records distinct. A second namespace uses replication factor two to exercise combined caps, permanent records, tiny samples and setless estimates. The script removes its temporary
network, certificates and containers on exit.

### Coverage

`just coverage` runs the unit tests and all live suites once, including stress
and generation checks. It requires Docker and curl. The live tests instrument
the exporter processes and keep the race detector on for the race-enabled
scenarios. Go counts each production statement once in the combined result,
even when multiple suites exercise it. The E2E-only scan barrier is excluded.

Open `coverage/index.html` for a source-level report. The ignored directory
also contains Go profiles `unit.out`, `live.out` and `combined.out`. CI runs
the same script, uploads the profiles and HTML as the `exporter-coverage`
artifact, and requires at least 90% combined statement coverage before release.
The threshold uses exact counts before rounding.

### Load and timeout tests

`just stress` runs in disposable Linux containers. It seeds 100,000 expiring
records with varying sizes and TTLs, then checks three complete scans with all
histograms and exact p50/p99 summaries enabled. During scanning, the test
sends four concurrent requests to `/metrics`, decodes the responses and
waits 50 ms between batches.
It requires at least 30 scrapes, p99 at most 500 ms and exporter peak resident
memory at most 128 MiB (Linux `VmHWM`, excluding the server and test process).
These are regression limits for this fixture. Larger sets still need explicit
sampling or record caps to bound exact quantile memory.

Use `just stress` for load measurements with an ordinary exporter build.
Coverage instrumentation adds overhead. Results depend on host load and
Docker resources.

The race-enabled phase verifies SIGTERM with a full result queue. On another
scan it pauses the database container while the consumer is blocked, then
releases the consumer so a metadata read hits its 700 ms total timeout. The
scan deadline is 30 seconds. The test checks for failure without publishing
a success timestamp or summary and verifies recovery after unpausing. The
multi-node suite separately exercises a 700 ms scan deadline with a 20 second
socket timeout. CI runs both suites.

### Other `just` recipes

```bash
just build                    # cross-compile linux/amd64 binary
just deploy <hostname>        # build, scp, and run on a remote host
just run-remote <hostname>    # run locally against a remote Aerospike node
```

Both `deploy` and `run-remote` read `testconf.yaml`. Docker publishes the configured metrics port on localhost for `run-remote`. Set `AS_USER`/`AS_PASS` env vars to override Aerospike credentials for `deploy` and `run-remote`.

## Publishing a release

Pull requests and pushes to `master` run unit tests, functional E2E, load and generation checks.
After all checks pass on a push to `master`, the workflow increments the highest stable tag's patch version
(for example, `v5.4.0` becomes `v5.4.1`) and tags the pushed commit.
If publication fails, rerun the failed workflow to reuse that tag.

GoReleaser publishes Linux and macOS archives for AMD64 and ARM64, Linux DEB
and RPM packages, and `checksums.txt` to [GitHub Releases](https://github.com/Alb0t/aerospike-ttl-exporter/releases).
Pushing a tag alone does not trigger a release.

## Migration (breaking rename)

One release unified all per-set distribution names into `<dimension>_<kind>`
(`expiry_count_*`, `expiry_bytes_*`, `size_bytes_*`). Update dashboards and
configs per these tables:

### Metrics

| Old | New | Notes |
|-----|-----|-------|
| `aerospike_ttl_counts_hist` | `aerospike_ttl_expiry_count_hist` | rename only |
| `aerospike_ttl_kib_hist` | `aerospike_ttl_expiry_bytes_hist` | **unit changed KiB → bytes** (multiply old thresholds by 1024); `storage_type` label removed |
| `aerospike_ttl_size_bytes_hist` | unchanged | `metadata_op` label removed |
| `aerospike_ttl_expiry_quantiles` | `aerospike_ttl_expiry_count_quantiles` | rename only |
| `aerospike_ttl_expiry_bytes_quantiles` | unchanged | |
| `aerospike_ttl_record_size_bytes_quantiles` | `aerospike_ttl_size_bytes_quantiles` | rename only |

### Config keys

| Old | New |
|-----|-----|
| `countsHistogramEnabled` | `ttlCountsHistogramEnabled` |
| `kbyteHistogramEnabled` | `ttlBytesHistogramEnabled` |

Config parsing is strict: a leftover old key fails at startup with an unknown-field
error rather than silently doing nothing.

## Graceful shutdown

On `SIGINT` or `SIGTERM`, the exporter cancels scan and discovery work, drains HTTP requests and closes the Aerospike client. Shutdown has a five-second grace period. If a blocking SDK call outlasts that period, the process exits with an error.
