package main

import (
	"bytes"
	"fmt"
	"log"
	"net"
	"os"
	"strconv"
	"strings"
	"time"

	asl "github.com/aerospike/aerospike-client-go/v6/logger"
	as "github.com/aerospike/aerospike-client-go/v8"
	"github.com/aerospike/aerospike-client-go/v8/types"
	logrus "github.com/sirupsen/logrus"
)

// Initialized before either scheduler starts. The client tends its seed hosts
// and reconnects after an outage without replacing the shared client.
var client *as.Client
var scanpol = as.NewScanPolicy()
var policy = as.NewPolicy()
var infoPolicy = as.NewInfoPolicy()
var buf bytes.Buffer
var measureOps []*as.Operation
var opPolicy *as.WritePolicy

const NON_EXPIRABLE_TTL_VALUE = 4294967295

func findLocalIps() error {
	// this function is used to find the local node that the code is running on.
	// by default, this is client.getnodes[0] - but if the node stops/starts, we don't want it
	// to automatically fail over to a DIFFERENT node. That would be bad.
	// this should only be called once.
	// mostly copy pasta from stack overflow
	logrus.Info("Fetching local interfaces")
	ifaces, ierr := net.Interfaces()
	if ierr != nil {
		logrus.Error("Error while retrieving net.Interfaces:", ierr)
	}
	for _, i := range ifaces {
		logrus.Debug("Fetching addr for iface")
		addrs, errAd := i.Addrs()
		if errAd != nil {
			logrus.Error("Error while retrieving interface addresss:", errAd)
		}
		for _, addr := range addrs {
			var ip net.IP
			switch v := addr.(type) {
			case *net.IPNet:
				ip = v.IP
			case *net.IPAddr:
				ip = v.IP
			}
			localIps[ip.String()] = true // storing this as a map in case we call twice, don't want dupes
		}
	}
	logrus.Debug("Printing localIp map:", localIps)
	return nil
}

func aeroInit() {
	logger := log.New(&buf, "AerospikeLogger: ", log.LstdFlags|log.Lshortfile)
	logger.SetOutput(os.Stdout)
	asl.Logger.SetLogger(logger)

	if config.Service.Verbose {
		asl.Logger.SetLevel(asl.DEBUG)
	} else {
		asl.Logger.SetLevel(asl.OFF)
	}
	clientPolicy, seed, err := config.Service.connectionPolicy()
	if err != nil {
		logrus.Fatal("Invalid Aerospike connection configuration: ", err)
	}
	logrus.Info("Connecting to ", seed, "...")
	c, err := as.NewClientWithPolicyAndHost(clientPolicy, seed)

	if err != nil || !c.IsConnected() {
		logrus.Fatal("Exception while establishing connection:", err)
	}
	client = c
	logrus.Info("Connected:", c.IsConnected())
	scanpol.IncludeBinData = false
}

func getReplicationFactor(n *as.Node, ns string) int64 {
	cmd := fmt.Sprintf("namespace/%s", ns)
	repl := getCount(n, "replication-factor", cmd, true)
	return repl
}

func countSet(n *as.Node, ns string, set string) int64 {
	repl := getReplicationFactor(n, ns)
	logrus.Debug("Found replication factor=", repl, " for ns ", ns)
	if repl == 0 {
		logrus.Warn("RF=0? Maybe namespace is typed wrong.")
		return 0
	}
	if set != NullSet {
		cmd := fmt.Sprintf("sets/%s/%s", ns, set)
		objCount := getCount(n, "objects", cmd, true)
		return (objCount / repl)
	} else {
		// no set specified — scan covers the entire namespace (all sets + null set),
		// so use total namespace object count for percentage calculations.
		cmd := fmt.Sprintf("namespace/%s", ns)
		totalNsObjects := getCount(n, "objects", cmd, true)
		logrus.Debug("Found total objects=", totalNsObjects, " for namespace ", ns)
		return (totalNsObjects / repl)
	}
}

func getCount(n *as.Node, statKey string, cmd string, single bool) int64 {
	// get count of some asinfo command
	// use single=true to break on the first match found, or single=false to get sum of all matches
	// infop := as.NewInfoPolicy()
	var count int64
	info, err := n.RequestInfo(infoPolicy, cmd)
	if err != nil {
		logrus.Error("Info request error for getCount:", err)
		return -1
	}
	vals := strings.Split(info[cmd], ";")
	for _, v := range vals {
		innerVals := strings.Split(v, ":")
		for _, val := range innerVals {
			if i := strings.Index(val, statKey); i > -1 {
				if strings.Split(val, "=")[0] == statKey {
					cnt, err := strconv.Atoi(val[i+len(statKey)+1:])
					if err != nil {
						return -1
					}
					count += int64(cnt)
					if single {
						break // early-exit if we only wanted 1 count from this
					}
				}
			}
		}
	}
	return count
}

func getLocalNode() *as.Node {
	logrus.Debug("Finding local node.")
	var localNode *as.Node
	c := client
	if c == nil || !c.IsConnected() {
		return nil
	}
	logrus.Debug("Fetching membership list..")
	nodes := c.GetNodes()
	if len(nodes) == 0 {
		return nil
	}
	logrus.Debug("Looping through active cluster nodes")
	if config.Service.SkipNodeCheck {
		localNode = nodes[0]
	} else {
		for _, node := range nodes {
			// convert the node to a string, then split that to find the addr

			nodeStr := fmt.Sprint(node)
			nodeAddrStrWithPort := strings.Split(nodeStr, " ")
			if nodeAddrStrWithPort == nil || len(nodeAddrStrWithPort) != 2 {
				logrus.Error("Did not find expected node format in client.GetNodes")
				continue
			}
			nodeaddrStr := strings.Split(nodeAddrStrWithPort[1], ":")[0]
			logrus.Debug("Comparing against local ip list..")
			for localIP := range localIps {
				if localIP == nodeaddrStr {
					logrus.Debug("found node with matching localip ", localIP, "==", node)
					localNode = node
				}
			}
		}
	}
	return localNode
}

func runner() {
	// Guard the whole scan cycle (not each set): the scheduler can fire again
	// while a previous runner is mid-loop, and overlapping runs would race on the
	// shared global scanpol/policy mutated per set in applyScanPolicy.
	if !running.CompareAndSwap(false, true) {
		logrus.Warn("Already running. Skipping.")
		return
	}
	defer running.Store(false)
	if config.Service.AutoDiscover {
		runnerDiscovery()
		return
	}
	logrus.Debug("Printing namespaces to monitor and their config below.")
	for _, x := range config.Monitor {
		logrus.Debugf("%+v", x)
	}
	for _, ovr := range config.Monitor {
		element := ovr.resolve(monconf{})
		hs, ok := ns_set_to_histSet[nsSetKey(element.Namespace, element.Set)]
		if !ok {
			logrus.Warnf("No collectors registered for %s:%s, skipping.", element.Namespace, element.Set)
			continue
		}
		scanOne(element, hs)
	}
}

// runnerDiscovery scans the sets published by the most recent discovery pass,
// fetching each set's live collectors from the discovery registry.
func runnerDiscovery() {
	v := effectiveSets.Load()
	if v == nil {
		logrus.Warn("Discovery has not populated any sets yet, skipping scan cycle.")
		return
	}
	sets := v.([]effectiveSet)
	for _, es := range sets {
		hs, ok := discoveryRegistry.get(es.key())
		if !ok {
			logrus.Warnf("No collectors registered for %s, skipping.", es.key())
			continue
		}
		scanOne(es.cfg, hs)
	}
}

// scanOne runs (and times) a single set's scan against the supplied collectors,
// updating the scan-time and last-updated gauges. Overlap protection lives in
// the caller: runner() holds the `running` guard for the entire scan cycle.
func scanOne(element monconf, hs *histSet) {
	startTime := float64(time.Now().Unix())
	if hs.quantiles != nil {
		hs.quantiles.reset()
	}
	err := updateStats(element.Namespace, element.Set, element, hs)
	finishTime := float64(time.Now().Unix())
	timeToUpdate := float64((finishTime - startTime))
	timeToUpdateMinutes := float64(timeToUpdate / 60)
	logrus.Info("Scan for ", element.Namespace, ":", element.Set, " took ", timeToUpdateMinutes, " minutes. Reporting as:", timeToUpdate, " seconds.")
	scanTimes.WithLabelValues(element.Namespace, element.Set).Set(timeToUpdate)

	if err != "" {
		logrus.Error("There was a problem updating the stats.", err)
	} else {
		if hs.quantiles != nil {
			hs.quantiles.finalize()
		}
		scanLastUpdated.WithLabelValues(element.Namespace, element.Set).Set(finishTime)
	}
}

// this stuff is pretty static. wanted it out of the way.
func initRecSizeVars() ([]*as.Operation, *as.WritePolicy) {
	writePolicy := as.NewWritePolicy(0, 0)
	writePolicy.Expiration = as.TTLDontUpdate //dont change the TTL of a record. should result in a no-op.
	writePolicy.MaxRetries = 10
	writePolicy.SleepBetweenRetries = 334 //334ms.
	writePolicy.TotalTimeout = 0          //let socket time it out.

	// Since the only operations are deemed 'Read Op' this will be a no-op. The writePolicy is demanded by the client driver anyway.
	operations := []*as.Operation{
		as.ExpReadOp("recordsize", as.ExpRecordSize(), as.ExpReadFlagDefault),
	}
	return operations, writePolicy
}

func measureRecordSize(client *as.Client, key *as.Key, operations []*as.Operation, policy *as.WritePolicy) (int, error) {
	// Apply the expression to a record
	record, err := client.Operate(policy, key, operations...)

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

	return recordsize, err
}

// simple function to take a human duration input like 1m20s and return a time.Duration output
func parseDur(dur string) time.Duration {
	parsedDur, err := time.ParseDuration(dur)
	if err != nil {
		panic(err)
	}
	return parsedDur
}

// scanErrMsg formats a ScanNode error into the updateStats return string ("" on
// success). A non-empty result tells scanOne to log the failure and skip the
// set's last-updated gauge. It is deliberately non-fatal: a single set's scan
// failure (e.g. a timeout on a large whole-namespace scan) must not take the
// whole exporter down, which logrus.Fatal would do.
func scanErrMsg(namespace, set string, err error) string {
	if err == nil {
		return ""
	}
	return fmt.Sprintf("scan failed for %s:%s: %v", namespace, set, err)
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
func processRecord(rec *as.Result, element monconf, hs *histSet, ttls *ttlRange) (bool, error) {
	expirable := rec.Record.Expiration != NON_EXPIRABLE_TTL_VALUE
	needsSize := element.SizeHistogramEnabled || (expirable && element.TTLBytesHistogramEnabled) || (hs.quantiles != nil && hs.quantiles.needsSize())
	var size int
	if needsSize {
		var err error
		size, err = measureRecordSize(client, rec.Record.Key, measureOps, opPolicy)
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

// applyScanPolicy configures the shared scan/read policies for one set's scan:
// timeouts, throttle, and the ScanPercent → MaxRecords sampling. Aerospike
// dropped native ScanPercent, so we approximate it with a record cap.
func applyScanPolicy(element monconf, localNode *as.Node, namespace, set string) {
	scanpol.TotalTimeout = parseDur(element.ScanTotalTimeout)
	scanpol.SocketTimeout = parseDur(element.ScanSocketTimeout)
	scanpol.RecordsPerSecond = element.RecordsPerSecond // 0 => no throttle (ahhh!!)
	switch {
	case element.ScanPercent > 0 && element.ScanPercent < 100:
		scanpol.MaxRecords = sampledMaxRecords(element, localNode, namespace, set)
	case element.ScanPercent >= 100:
		logrus.Warn("Setting max records to 0 to scan 100% of data, seems kinda silly so warning you..")
		scanpol.MaxRecords = 0
	default:
		scanpol.MaxRecords = int64(element.Recordcount)
	}
	policy.TotalTimeout = parseDur(element.PolicyTotalTimeout)
	policy.SocketTimeout = parseDur(element.PolicySocketTimeout)
	// The synthetic null set must count ONLY set-less records. A bare set=""
	// scan is namespace-wide, so filter server-side to records whose set name
	// is empty. scanpol is a shared global reused across sets, so clear the
	// filter for named sets or it would leak onto the next scan in the loop.
	if set == NullSet {
		scanpol.FilterExpression = as.ExpEq(as.ExpSetName(), as.ExpStringVal(""))
	} else {
		scanpol.FilterExpression = nil
	}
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

func updateStats(namespace string, set string, element monconf, hs *histSet) string {
	logrus.Debug("Running:", running.Load())
	localNode := getLocalNode()
	if localNode == nil {
		return "No connected local Aerospike node"
	}
	if _, err := localNode.WarmUp(5); err != nil {
		return fmt.Sprintf("Node warmup failed: %v", err)
	}

	logrus.WithFields(logrus.Fields{
		"namespace": namespace,
		"set":       set,
	}).Info("Begin scan/inspection.")
	applyScanPolicy(element, localNode, namespace, set)

	recs, err := client.ScanNode(scanpol, localNode, namespace, scanSet(set))
	var ttls ttlRange

	if msg := scanErrMsg(namespace, set, err); msg != "" {
		logrus.Error(msg)
		return msg
	}

	// measureRecordSize is needed by both the expiry-bytes and size histograms; initialize
	// its read-only (TTLDontUpdate) policy once when either is enabled so the
	// metadata read never falls back to the client's default write policy.
	quantilesNeedSize := hs.quantiles != nil && hs.quantiles.needsSize()
	if element.TTLBytesHistogramEnabled || element.SizeHistogramEnabled || quantilesNeedSize {
		measureOps, opPolicy = initRecSizeVars()
	}
	counts, scanErr := drainScan(recs, element, hs, &ttls)
	if scanErr != nil {
		return scanErrMsg(namespace, set, scanErr)
	}
	ttls.publish(namespace, set)
	logrus.WithFields(logrus.Fields{
		"total(records exported)": counts.exported,
		"totalInspected":          counts.inspected,
		"namespace":               namespace,
		"set":                     set,
	}).Info("Scan complete.")
	return ""
}

// scanCounts holds the per-scan tallies returned by drainScan.
type scanCounts struct {
	exported  int // records counted into the histograms
	inspected int // records pulled from the scan (incl. non-expirable)
}

// drainScan iterates one node's scan result set, feeding each record through
// processRecord, and stops early once the configured Recordcount cap is hit.
func drainScan(recs *as.Recordset, element monconf, hs *histSet, ttls *ttlRange) (scanCounts, error) {
	var c scanCounts
	for rec := range recs.Results() {
		if config.Service.Verbose && element.ReportCount > 0 && c.exported%element.ReportCount == 0 {
			logrus.Info("Processed ", c.exported, " records...")
		}
		if rec.Err != nil {
			recs.Close()
			return c, rec.Err
		}
		c.inspected++
		expirable, err := processRecord(rec, element, hs, ttls)
		if err != nil {
			recs.Close()
			return c, err
		}
		if expirable {
			c.exported++
		}
		if element.Recordcount != -1 && c.exported >= element.Recordcount {
			logrus.Debug("Retrieved ", c.exported, " records. Which is >= the limit specified of ", element.Recordcount, ". Will terminate query now.")
			recs.Close() // close the record set to stop the query
			break
		}
	}
	return c, nil
}
