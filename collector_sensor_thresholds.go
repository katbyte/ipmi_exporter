// Copyright 2026 The Prometheus Authors
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package main

import (
	"math"
	"strconv"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/prometheus-community/ipmi_exporter/freeipmi"
)

const (
	SensorThresholdsCollectorName CollectorName = "sensor-thresholds"
)

var sensorThresholdDesc = prometheus.NewDesc(
	prometheus.BuildFQName(namespace, "sensor", "threshold"),
	"Reading at which the BMC calls a sensor's state a warning (non_critical), critical or beyond repair (non_recoverable), in the sensor's own unit.",
	[]string{"id", "name", "type", "threshold"},
	nil,
)

// sensorThresholdNames are the thresholds a sensor can have, in the order they are listed.
var sensorThresholdNames = [6]string{"lower_non_recoverable", "lower_critical", "lower_non_critical", "upper_non_critical", "upper_critical", "upper_non_recoverable"}

// sensorThresholdsMaxAge is how long a BMC's thresholds are kept before they are read again.
const sensorThresholdsMaxAge = time.Hour

// sensorThresholdsNow is the clock the thresholds are timed with. A variable so tests can set it.
var sensorThresholdsNow = time.Now

// sensorThresholds is the one place thresholds are kept between scrapes, for every target. They are settings, so they hardly ever change.
var sensorThresholds = sensorThresholdsCache{targets: map[string]*sensorThresholdsEntry{}}

// sensorThresholdsEntry is one BMC's thresholds as last read, and when that was.
type sensorThresholdsEntry struct {
	thresholds []freeipmi.SensorThresholds
	read       time.Time
}

type sensorThresholdsCache struct {
	sync.Mutex
	targets map[string]*sensorThresholdsEntry
}

// fresh says whether a BMC's thresholds are recent enough not to read again.
func (c *sensorThresholdsCache) fresh(host string) bool {
	c.Lock()
	defer c.Unlock()

	entry, ok := c.targets[host]
	return ok && sensorThresholdsNow().Sub(entry.read) <= sensorThresholdsMaxAge
}

// store keeps a BMC's thresholds as just read.
func (c *sensorThresholdsCache) store(host string, thresholds []freeipmi.SensorThresholds) {
	c.Lock()
	defer c.Unlock()

	c.targets[host] = &sensorThresholdsEntry{thresholds: thresholds, read: sensorThresholdsNow()}
}

// get is a BMC's thresholds as last read.
func (c *sensorThresholdsCache) get(host string) []freeipmi.SensorThresholds {
	c.Lock()
	defer c.Unlock()

	if entry, ok := c.targets[host]; ok {
		return entry.thresholds
	}
	return nil
}

type SensorThresholdsCollector struct{}

func (c SensorThresholdsCollector) Name() CollectorName {
	return SensorThresholdsCollectorName
}

func (c SensorThresholdsCollector) Cmd() string {
	return "ipmimonitoring"
}

func (c SensorThresholdsCollector) Args() []string {
	return []string{
		"--quiet-cache",
		"--ignore-unrecognized-events",
		"--comma-separated-output",
		"--no-header-output",
		"--sdr-cache-recreate",
		"--output-sensor-state",
		"--output-sensor-thresholds",
	}
}

// Resting says the tool need not run: the thresholds read earlier are still recent.
func (c SensorThresholdsCollector) Resting(target ipmiTarget) bool {
	return sensorThresholds.fresh(target.host)
}

func (c SensorThresholdsCollector) Collect(result freeipmi.Result, ch chan<- prometheus.Metric, target ipmiTarget) (int, error) {
	// An empty result is a scrape the tool rested through. A read that failed is tried again at the next scrape.
	if !result.Empty() {
		thresholds, err := freeipmi.GetSensorThresholds(result, target.config.ExcludeSensorIDs)
		if err != nil {
			logger.Error("Failed to collect sensor thresholds", "target", targetName(target.host), "error", err)
			return 0, err
		}
		sensorThresholds.store(target.host, thresholds)
	}

	collectSensorThresholds(ch, sensorThresholds.get(target.host))
	return 1, nil
}

// collectSensorThresholds reports each threshold a sensor has. A fan measured in percent is reported as a ratio, as its reading is.
func collectSensorThresholds(ch chan<- prometheus.Metric, thresholds []freeipmi.SensorThresholds) {
	for _, data := range thresholds {
		scale := 1.0
		if data.Unit == "%" && data.Type == "Fan" {
			scale = 0.01
		}

		for i, value := range data.Values {
			if !math.IsNaN(value) {
				ch <- prometheus.MustNewConstMetric(sensorThresholdDesc, prometheus.GaugeValue, value*scale, strconv.FormatInt(data.ID, 10), data.Name, data.Type, sensorThresholdNames[i])
			}
		}
	}
}
