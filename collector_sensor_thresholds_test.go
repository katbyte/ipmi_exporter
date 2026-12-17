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
	"bytes"
	"fmt"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	ipmitypes "github.com/bougou/go-ipmi/pkg/types"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/prometheus-community/ipmi_exporter/freeipmi"
)

// sensorThresholdsExpected is what the made-up sensor listing below reports. The fan in percent is given as a ratio, as its reading is.
const sensorThresholdsExpected = `
# HELP ipmi_sensor_threshold Reading at which the BMC calls a sensor's state a warning (non_critical), critical or beyond repair (non_recoverable), in the sensor's own unit.
# TYPE ipmi_sensor_threshold gauge
ipmi_sensor_threshold{id="4",name="CPU Temp",threshold="lower_critical",type="Temperature"} 5
ipmi_sensor_threshold{id="4",name="CPU Temp",threshold="lower_non_critical",type="Temperature"} 10
ipmi_sensor_threshold{id="4",name="CPU Temp",threshold="lower_non_recoverable",type="Temperature"} 5
ipmi_sensor_threshold{id="4",name="CPU Temp",threshold="upper_critical",type="Temperature"} 95
ipmi_sensor_threshold{id="4",name="CPU Temp",threshold="upper_non_critical",type="Temperature"} 90
ipmi_sensor_threshold{id="4",name="CPU Temp",threshold="upper_non_recoverable",type="Temperature"} 100
ipmi_sensor_threshold{id="71",name="FAN1",threshold="lower_critical",type="Fan"} 420
ipmi_sensor_threshold{id="272",name="Fan Duty",threshold="lower_critical",type="Fan"} 0.1
# HELP ipmi_up '1' if a scrape of the IPMI device was successful, '0' otherwise.
# TYPE ipmi_up gauge
ipmi_up{collector="sensor-thresholds"} 1
`

func TestSensorThresholdsCollector(t *testing.T) {
	// A stand-in for ipmimonitoring that notes each time it is run, and fails while a file named "broken" is there.
	dir := t.TempDir()
	runs, broken := filepath.Join(dir, "runs"), filepath.Join(dir, "broken")
	script := `#!/bin/sh
echo "$*" >> "` + runs + `"
[ -e "` + broken + `" ] && { echo "connection timeout" >&2; exit 1; }
cat <<END
4,CPU Temp,Temperature,Nominal,41.00,C,5.00,5.00,10.00,90.00,95.00,100.00,'OK'
71,FAN1,Fan,Nominal,1400.00,RPM,N/A,420.00,N/A,N/A,N/A,N/A,'OK'
138,Chassis Intru,Physical Security,Nominal,N/A,N/A,N/A,N/A,N/A,N/A,N/A,N/A,'OK'
205,12V,Voltage,Nominal,12.19,V,9.68,9.94,N/A,N/A,13.28,13.54,'OK'
272,Fan Duty,Fan,Nominal,40.00,%,N/A,10.00,N/A,N/A,N/A,N/A,'OK'
END
`
	if err := os.WriteFile(filepath.Join(dir, "ipmimonitoring"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	oldPath, oldLogger, oldNative, oldNow, now := *executablesPath, logger, *nativeIPMI, sensorThresholdsNow, time.Now()
	t.Cleanup(func() {
		*executablesPath, logger, *nativeIPMI, sensorThresholdsNow = oldPath, oldLogger, oldNative, oldNow
	})
	*executablesPath, logger, *nativeIPMI = dir, slog.New(slog.DiscardHandler), false
	sensorThresholdsNow = func() time.Time { return now }

	sensorThresholds.Lock()
	clear(sensorThresholds.targets)
	sensorThresholds.Unlock()

	config := IPMIConfig{Collectors: []CollectorName{SensorThresholdsCollectorName}, ExcludeSensorIDs: []int64{205}}
	c := metaCollector{target: targetLocal, module: "test", config: &SafeConfig{C: &Config{Modules: map[string]IPMIConfig{"test": config}}}}

	ran := func() int {
		lines, err := os.ReadFile(runs)
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		return bytes.Count(lines, []byte("\n"))
	}

	// The first scrape reads the thresholds. Scrapes within the hour report them without reading again, and the first one after it reads again.
	for _, step := range []struct {
		wait time.Duration
		runs int
	}{{0, 1}, {time.Minute, 1}, {sensorThresholdsMaxAge - time.Minute, 1}, {2 * time.Second, 2}} {
		now = now.Add(step.wait)

		if err := testutil.CollectAndCompare(c, strings.NewReader(sensorThresholdsExpected), "ipmi_sensor_threshold", "ipmi_up"); err != nil {
			t.Error(err)
		}
		if got := ran(); got != step.runs {
			t.Errorf("after %v the tool had run %d times, want %d", step.wait, got, step.runs)
		}
	}

	lines, err := os.ReadFile(runs)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(lines, []byte("--output-sensor-thresholds")) {
		t.Errorf("the tool was not asked for thresholds: %s", lines)
	}

	// A read that fails reports nothing, and is tried again at the next scrape.
	if err := os.WriteFile(broken, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	now = now.Add(2 * sensorThresholdsMaxAge)

	for _, runs := range []int{3, 4} {
		if err := testutil.CollectAndCompare(c, strings.NewReader("# HELP ipmi_up '1' if a scrape of the IPMI device was successful, '0' otherwise.\n# TYPE ipmi_up gauge\nipmi_up{collector=\"sensor-thresholds\"} 0\n"), "ipmi_sensor_threshold", "ipmi_up"); err != nil {
			t.Error(err)
		}
		if got := ran(); got != runs {
			t.Errorf("the tool had run %d times, want %d", got, runs)
		}
	}
}

// TestSensorThresholdsNative: only the thresholds a sensor lets be read are kept, in the same order and by the same names as the other version.
func TestSensorThresholdsNative(t *testing.T) {
	sensor := &ipmitypes.Sensor{Number: 4, Name: "CPU Temp", SensorType: ipmitypes.SensorTypeTemperature}
	sensor.Threshold.LCR, sensor.Threshold.UNC, sensor.Threshold.UCR, sensor.Threshold.UNR = 5, 90, 95, 100
	sensor.Threshold.Mask.LCR.Readable, sensor.Threshold.Mask.UNC.Readable, sensor.Threshold.Mask.UCR.Readable = true, true, true

	got, ok := sensorThresholdsFrom(sensor)
	nan := math.NaN()
	want := freeipmi.SensorThresholds{ID: 4, Name: "CPU Temp", Type: "Temperature", Values: [6]float64{nan, 5, nan, 90, 95, nan}}
	if !ok || fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("got %v %v, want %v", got, ok, want)
	}

	// A fan measured in percent is marked so that it is reported as a ratio.
	fan := &ipmitypes.Sensor{Number: 7, Name: "Fan Duty", SensorType: ipmitypes.SensorTypeFan, SensorUnit: ipmitypes.SensorUnit{Percentage: true, BaseUnit: ipmitypes.SensorUnitType_RPM}}
	fan.Threshold.LCR, fan.Threshold.Mask.LCR.Readable = 10, true
	if got, _ := sensorThresholdsFrom(fan); got.Unit != "%" || got.Type != "Fan" {
		t.Errorf("got unit %q and type %q for a fan in percent", got.Unit, got.Type)
	}

	if _, ok := sensorThresholdsFrom(&ipmitypes.Sensor{Number: 9, Name: "Chassis Intru"}); ok {
		t.Error("a sensor with no thresholds was kept")
	}
}
