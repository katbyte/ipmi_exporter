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
	"context"
	"math"
	"slices"

	ipmitypes "github.com/bougou/go-ipmi/pkg/types"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/prometheus-community/ipmi_exporter/freeipmi"
)

type SensorThresholdsNativeCollector struct{}

func (c SensorThresholdsNativeCollector) Name() CollectorName {
	// The name is intentionally the same as the non-native collector
	return SensorThresholdsCollectorName
}

func (c SensorThresholdsNativeCollector) Cmd() string {
	return ""
}

func (c SensorThresholdsNativeCollector) Args() []string {
	return []string{}
}

func (c SensorThresholdsNativeCollector) Collect(_ freeipmi.Result, ch chan<- prometheus.Metric, target ipmiTarget) (int, error) {
	if !sensorThresholds.fresh(target.host) {
		thresholds, err := sensorThresholdsNative(target)
		if err != nil {
			logger.Error("Failed to collect sensor thresholds", "target", targetName(target.host), "error", err)
			return 0, err
		}
		sensorThresholds.store(target.host, thresholds)
	}

	collectSensorThresholds(ch, sensorThresholds.get(target.host))
	return 1, nil
}

// sensorThresholdsNative reads every sensor's thresholds from the BMC. Sensors with none are left out.
func sensorThresholdsNative(target ipmiTarget) ([]freeipmi.SensorThresholds, error) {
	ctx := context.TODO()
	client, err := NewNativeClient(ctx, target)
	if err != nil {
		return nil, err
	}
	defer CloseNativeClient(ctx, client)

	sensors, err := client.GetSensors(ctx, func(sensor *ipmitypes.Sensor) bool {
		return !slices.Contains(target.config.ExcludeSensorIDs, int64(sensor.Number))
	})
	if err != nil {
		return nil, err
	}

	var result []freeipmi.SensorThresholds
	for _, sensor := range sensors {
		if data, ok := sensorThresholdsFrom(sensor); ok {
			result = append(result, data)
		}
	}
	return result, nil
}

// sensorThresholdsFrom is one sensor's thresholds, and whether it has any the BMC lets be read.
func sensorThresholdsFrom(sensor *ipmitypes.Sensor) (freeipmi.SensorThresholds, bool) {
	t, mask := sensor.Threshold, sensor.Threshold.Mask
	data := freeipmi.SensorThresholds{ID: int64(sensor.Number), Name: sensor.Name, Type: sensor.SensorType.String()}
	if sensor.SensorUnit.Percentage && sensor.SensorUnit.BaseUnit == ipmitypes.SensorUnitType_RPM {
		data.Unit, data.Type = "%", "Fan"
	}

	readable := [6]bool{mask.LNR.Readable, mask.LCR.Readable, mask.LNC.Readable, mask.UNC.Readable, mask.UCR.Readable, mask.UNR.Readable}
	values := [6]float64{t.LNR, t.LCR, t.LNC, t.UNC, t.UCR, t.UNR}

	found := false
	for i := range values {
		data.Values[i] = math.NaN()
		if readable[i] {
			data.Values[i], found = values[i], true
		}
	}
	return data, found
}
