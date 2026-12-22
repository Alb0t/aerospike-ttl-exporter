//go:build e2e

package main

import (
	"fmt"
	"os"
	"time"

	log "github.com/sirupsen/logrus"
)

// The Docker harness pauses the consumer after ten records without stopping
// discovery, the SDK producer or the HTTP listener. No hook in release builds.
type scanBarrier struct{}

func init() {
	if os.Getenv("TTL_E2E_DISPOSABLE") == "1" {
		log.AddHook(scanBarrier{})
	}
}
func (scanBarrier) Levels() []log.Level { return []log.Level{log.InfoLevel} }
func (scanBarrier) Fire(e *log.Entry) error {
	if e.Message != "Scan progress" {
		return nil
	}
	set := e.Data["set"]
	if set == "pressure" {
		// A receive just freed one slot, and a blocked sender can already
		// have refilled it. Wait for an actually full queue.
		if e.Data["queued"] != e.Data["capacity"] || e.Data["capacity"] == 0 {
			return nil
		}
	} else if (set != "NULLSET" && set != "late") || e.Data["inspected"] != 10 {
		return nil
	}
	path := fmt.Sprintf("/tmp/pause-%s", set)
	if err := os.Rename(path, path+".paused"); os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return err
	}
	deadline := time.Now().Add(45 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path + ".paused"); os.IsNotExist(err) {
			return nil
		}
		select {
		case <-e.Context.Done():
			return nil
		case <-time.After(20 * time.Millisecond):
		}
	}
	panic("scan barrier timed out: " + path)
}
