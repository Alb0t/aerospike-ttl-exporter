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
	if e.Message != "Scan progress" || e.Data["exported"] != 10 {
		return nil
	}
	set := e.Data["set"]
	if set != "NULLSET" && set != "late" {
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
		time.Sleep(20 * time.Millisecond)
	}
	panic("scan barrier timed out: " + path)
}
