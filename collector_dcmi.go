// Copyright 2021 The Prometheus Authors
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
	"github.com/prometheus/client_golang/prometheus"

	"github.com/prometheus-community/ipmi_exporter/freeipmi"
)

const (
	DCMICollectorName CollectorName = "dcmi"
)

var powerConsumptionDesc = prometheus.NewDesc(
	prometheus.BuildFQName(namespace, "dcmi", "power_consumption_watts"),
	"Current power consumption in Watts.",
	[]string{},
	nil,
)

var (
	powerMeasurementStateDesc = prometheus.NewDesc(
		prometheus.BuildFQName(namespace, "dcmi", "power_measurement_state"),
		"Whether the BMC is measuring power consumption (1=active, 0=not available).",
		[]string{},
		nil,
	)

	powerMinimumDesc = prometheus.NewDesc(
		prometheus.BuildFQName(namespace, "dcmi", "power_minimum_watts"),
		"Lowest power consumption over the sampling period in Watts.",
		[]string{},
		nil,
	)

	powerMaximumDesc = prometheus.NewDesc(
		prometheus.BuildFQName(namespace, "dcmi", "power_maximum_watts"),
		"Highest power consumption over the sampling period in Watts.",
		[]string{},
		nil,
	)

	powerAverageDesc = prometheus.NewDesc(
		prometheus.BuildFQName(namespace, "dcmi", "power_average_watts"),
		"Average power consumption over the sampling period in Watts.",
		[]string{},
		nil,
	)

	powerSamplingPeriodDesc = prometheus.NewDesc(
		prometheus.BuildFQName(namespace, "dcmi", "power_sampling_period_seconds"),
		"Length of the sampling period the lowest, highest and average power consumption cover, in seconds.",
		[]string{},
		nil,
	)

	powerTimestampDesc = prometheus.NewDesc(
		prometheus.BuildFQName(namespace, "dcmi", "power_timestamp_seconds"),
		"When the BMC took the power reading, by its own clock, in seconds since 1970.",
		[]string{},
		nil,
	)
)

type DCMICollector struct{}

func (c DCMICollector) Name() CollectorName {
	return DCMICollectorName
}

func (c DCMICollector) Cmd() string {
	return "ipmi-dcmi"
}

func (c DCMICollector) Args() []string {
	return []string{"--get-system-power-statistics"}
}

func (c DCMICollector) Collect(result freeipmi.Result, ch chan<- prometheus.Metric, target ipmiTarget) (int, error) {
	currentPowerConsumption, err := freeipmi.GetCurrentPowerConsumption(result)
	if err != nil {
		logger.Error("Failed to collect DCMI data", "target", targetName(target.host), "error", err)
		return 0, err
	}
	// Returned value negative == Power Measurement is not avail
	if currentPowerConsumption > -1 {
		ch <- prometheus.MustNewConstMetric(
			powerConsumptionDesc,
			prometheus.GaugeValue,
			currentPowerConsumption,
		)

		if stats, err := freeipmi.GetPowerStatistics(result); err != nil {
			logger.Debug("No DCMI power statistics", "target", targetName(target.host), "error", err)
		} else {
			collectPowerStatistics(ch, stats)
		}
	}
	collectPowerMeasurementState(ch, currentPowerConsumption > -1)

	return 1, nil
}

// collectPowerMeasurementState reports whether the BMC is measuring power.
func collectPowerMeasurementState(ch chan<- prometheus.Metric, active bool) {
	state := 0.0
	if active {
		state = 1
	}
	ch <- prometheus.MustNewConstMetric(powerMeasurementStateDesc, prometheus.GaugeValue, state)
}

// collectPowerStatistics reports the power the BMC has seen the machine draw over its sampling period.
func collectPowerStatistics(ch chan<- prometheus.Metric, stats freeipmi.PowerStatistics) {
	ch <- prometheus.MustNewConstMetric(powerMinimumDesc, prometheus.GaugeValue, stats.Minimum)
	ch <- prometheus.MustNewConstMetric(powerMaximumDesc, prometheus.GaugeValue, stats.Maximum)
	ch <- prometheus.MustNewConstMetric(powerAverageDesc, prometheus.GaugeValue, stats.Average)
	ch <- prometheus.MustNewConstMetric(powerSamplingPeriodDesc, prometheus.GaugeValue, stats.Period)
	ch <- prometheus.MustNewConstMetric(powerTimestampDesc, prometheus.GaugeValue, stats.Time)
}
