//go:build e2e

package e2e

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	as "github.com/aerospike/aerospike-client-go/v8"
)

func configFile(t *testing.T, service, monitor string) string {
	t.Helper()
	file := t.TempDir() + "/exporter.yaml"
	cfg := fmt.Sprintf(`service:
  frequencySecs: 120
%s
monitor:
  - namespace: test
    set: data
    ttlBuckets: {mode: static, static: [600s, 1800s]}
    quantileTargets: [0.5]
%s
`, service, monitor)
	check(t, os.WriteFile(file, []byte(cfg), 0600))
	return file
}

func TestPKI(t *testing.T) {
	if os.Getenv("TTL_PARITY") != "1" {
		t.Skip("requires disposable PKI server")
	}
	ca, err := os.ReadFile("/pki/ca.pem")
	check(t, err)
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(ca)
	cert, err := tls.LoadX509KeyPair("/tmp/admin.pem", "/tmp/admin.key")
	check(t, err)
	policy := as.NewClientPolicy()
	policy.AuthMode = as.AuthModePKI
	policy.TlsConfig = &tls.Config{RootCAs: roots, Certificates: []tls.Certificate{cert}}
	host := as.NewHost("127.0.0.1", 4333)
	host.TLSName = "exporter"
	deadline := time.Now().Add(15 * time.Second)
	for {
		c, e := as.NewClientWithPolicyAndHost(policy, host)
		if e == nil {
			defer c.Close()
			check(t, c.GrantRoles(nil, "admin", []string{"read-write"}))
			check(t, c.CreateUser(nil, "reader", "fixture-only", []string{"read"}))
			put(t, c, "test", "data", "sample", 900, 16)
			break
		}
		if time.Now().After(deadline) {
			t.Fatal(e)
		}
		time.Sleep(500 * time.Millisecond)
	}
	service := `  authMode: pki
  aerospikePort: 4333
  tlsName: exporter
  tlsCAFile: /pki/ca.pem
  tlsCertFile: /tmp/reader.pem
  tlsKeyFile: /tmp/reader.key`
	stop := start(t, configFile(t, service, ""))
	s := series{"test", "data"}
	m := await(t, "PKI scan", func(m snapshot) bool { return m[s.key("scan_last_updated")] > 0 })
	m.expect(t, s.key("expiry_count_hist_count", "ttlUnit", "seconds"), 1)
	stop(syscall.SIGTERM)

	// A valid certificate from the same CA with no corresponding Aerospike user.
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "/tmp/exporter", "-configFile", configFile(t, strings.ReplaceAll(service, "reader", "unknown"), "")).CombinedOutput()
	if err == nil || ctx.Err() != nil || !strings.Contains(string(out), "INVALID_USER") {
		t.Fatalf("expected rejected identity: %v %s", err, out)
	}
}

func TestCluster(t *testing.T) {
	if os.Getenv("TTL_PARITY") != "1" {
		t.Skip("requires disposable two-node cluster")
	}
	c := connect(t)
	deadline := time.Now().Add(40 * time.Second)
	for {
		nodes := c.GetNodes()
		ready := len(nodes) == 2
		for _, n := range nodes {
			info, e := n.RequestInfo(as.NewInfoPolicy(), "statistics")
			ready = ready && e == nil && strings.Contains(info["statistics"], "cluster_size=2;") && strings.Contains(info["statistics"], "migrate_partitions_remaining=0;")
		}
		if ready {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("cluster not stable: %v", nodes)
		}
		time.Sleep(500 * time.Millisecond)
	}
	const total = 1000
	for i := 0; i < total; i++ {
		k, e := as.NewKey("test", "data", i)
		check(t, e)
		check(t, c.Put(as.NewWritePolicy(0, 900), k, as.BinMap{"v": i}))
	}
	// RF=1 makes the two local record counts disjoint. Check against an
	// independent inventory of every node, including the peer we must skip.
	var sum, local int

	for _, n := range c.GetNodes() {
		rs, e := c.ScanNode(nil, n, "test", "data")
		check(t, e)
		count := 0
		for r := range rs.Results() {
			check(t, r.Err)
			count++
		}
		if count == 0 {
			t.Fatalf("empty node: %v", n)
		}
		sum += count
		// The client was seeded via loopback in the first node's network namespace.
		if n.GetHost().Name == "127.0.0.1" {
			local = count
		}
		t.Logf("%v: %d records", n, count)
	}
	if sum != total || local == 0 {
		t.Fatalf("unexpected inventory: local=%d total=%d", local, sum)
	}
	s := series{"test", "data"}
	run := func(t *testing.T, options string) snapshot {
		stop := start(t, configFile(t, "  aerospikeAddr: peer", options))
		m := await(t, "scan duration", func(m snapshot) bool { return m[s.key("scan_time_seconds")] > 0 })
		stop(syscall.SIGTERM)
		return m
	}
	t.Run("local-throttled", func(t *testing.T) {
		m := run(t, "    recordsPerSecond: 100")
		m.expect(t, s.key("expiry_count_hist_count", "ttlUnit", "seconds"), float64(local))
		elapsed := m[s.key("scan_time_seconds")]
		if elapsed < float64(local)/100-1.5 || elapsed > 20 {
			t.Errorf("unexpected throttled duration: %.3fs", elapsed)
		}
	})
	t.Run("percent", func(t *testing.T) {
		m := run(t, "    scanPercent: 25")
		m.expect(t, s.key("expiry_count_hist_count", "ttlUnit", "seconds"), float64(local/4))
	})
	t.Run("cap", func(t *testing.T) {
		m := run(t, "    recordCount: 30")
		m.expect(t, s.key("expiry_count_hist_count", "ttlUnit", "seconds"), 30)
	})
	t.Run("timeout", func(t *testing.T) {
		m := run(t, "    recordsPerSecond: 10\n    scanTotalTimeout: 700ms\n    scanSocketTimeout: 700ms")
		elapsed := m[s.key("scan_time_seconds")]
		if elapsed < 0.4 || elapsed > 5 {
			t.Errorf("unexpected timeout duration: %.3fs", elapsed)
		}
		m.absent(t, s, "scan_last_updated", "quantile_last_refresh", "expiry_count_quantiles")
	})
}
