// Copyright The Prometheus Authors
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
	"context"
	"fmt"
	"log/slog"
	"math"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bougou/go-ipmi/pkg/bmc"
	"github.com/bougou/go-ipmi/pkg/clock"
	"github.com/bougou/go-ipmi/pkg/hal/mock"
	"github.com/bougou/go-ipmi/pkg/handlers"
	"github.com/bougou/go-ipmi/pkg/server"
	"github.com/bougou/go-ipmi/pkg/transport/udp"
	ipmitypes "github.com/bougou/go-ipmi/pkg/types"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"
	"go.yaml.in/yaml/v2"
)

// pmbusTestAnswers are a real power supply's answers, read through a shelf's BMC, with a made-up serial.
var pmbusTestAnswers = map[uint8][]byte{
	pmbusVoutMode:   {0x17},
	pmbusReadVin:    {0xc7, 0xf1},
	pmbusReadIin:    {0x59, 0xc1},
	pmbusReadVout:   {0x8c, 0x18},
	pmbusReadIout:   {0xa1, 0xd2},
	pmbusReadTemp1:  {0x2a, 0x00},
	pmbusReadTemp2:  {0x30, 0x00},
	pmbusReadFan1:   {0xe4, 0x28},
	pmbusReadPout:   {0x08, 0xf2},
	pmbusReadPin:    {0x64, 0xf2},
	pmbusReadEin:    {0x06, 0x8a, 0x37, 0xa7, 0x2c, 0xe7, 0x54},
	pmbusReadEout:   {0x06, 0x10, 0x2f, 0x8e, 0x2c, 0xe7, 0x54},
	pmbusReadTemp3:  {0x30, 0x00},
	pmbusMfrPinMax:  {0x4f, 0x11},
	pmbusMfrPoutMax: {0xe8, 0x03},
	pmbusMfrID:      []byte("\x0aSUPERMICRO"),
	pmbusMfrModel:   []byte("\x0cPWS-1K23A-1R"),
	pmbusMfrSerial:  []byte("\x0fP1K2AXX00XX0000"),

	// It has been asked something it doesn't support, and says so. Nothing else is wrong with it.
	pmbusStatusWord:   {0x02, 0x00},
	pmbusStatusVout:   {0x00},
	pmbusStatusIout:   {0x00},
	pmbusStatusInput:  {0x00},
	pmbusStatusTemp:   {0x00},
	pmbusStatusCml:    {0x80},
	pmbusStatusFans12: {0x00},

	pmbusCapability:      {0x90},
	pmbusFanConfig12:     {0x80},
	pmbusIoutOcWarnLimit: {0x62, 0x00},
	pmbusOtWarnLimit:     {0x69, 0x00},
	pmbusRevision:        {0x22},
	pmbusMfrRevision:     []byte("\x06REV2.2"),
	pmbusMfrVinMin:       {0x5a, 0x00},
	pmbusMfrVinMax:       {0x08, 0x01},
	pmbusMfrIoutMax:      {0x53, 0x00},
	pmbusMfrTambientMax:  {0x32, 0x00},
	pmbusMfrTambientMin:  {0x00, 0x00},
	pmbusMfrMaxTemp1:     {0x32, 0x00},
	pmbusMfrMaxTemp2:     {0x6e, 0x00},
}

// pmbusTestAnswer is the test supply's answer to a read. Text asked for one byte at a time gives its length, as a real supply does.
func pmbusTestAnswer(command, length uint8) ([]byte, bool) {
	answer, ok := pmbusTestAnswers[command]
	if ok && length == 1 {
		answer = answer[:1]
	}
	return answer, ok && len(answer) == int(length)
}

// pmbusTestSupplies are one power supply that answers and one that doesn't.
var pmbusTestSupplies = []PowerSupplyConfig{{Bus: 0x03, Address: 0x78}, {Name: "rear", Bus: 0x03, Address: 0x7a}}

// pmbusExpectedInfo is the part that takes two scrapes to appear: the first only learns how long each text is.
const pmbusExpectedInfo = `# HELP ipmi_psu_info Constant metric with value '1' naming a power supply's maker, model, serial number and revisions.
# TYPE ipmi_psu_info gauge
ipmi_psu_info{capability="0x90",fan_config="0x80",manufacturer="SUPERMICRO",model="PWS-1K23A-1R",pmbus_version="1.2",psu="1",revision="REV2.2",serial="P1K2AXX00XX0000"} 1
`

// pmbusExpected is what both versions report for them.
const pmbusExpected = `
# HELP ipmi_psu_fan_speed_rpm Speed of a power supply's fan in rotations per minute.
# TYPE ipmi_psu_fan_speed_rpm gauge
ipmi_psu_fan_speed_rpm{psu="1"} 7296
` + pmbusExpectedInfo + `# HELP ipmi_psu_input_amperes Current a power supply draws at its input, in amperes.
# TYPE ipmi_psu_input_amperes gauge
ipmi_psu_input_amperes{psu="1"} 1.34765625
# HELP ipmi_psu_input_joules_total Energy a power supply has drawn at its input since the exporter first read it, in joules.
# TYPE ipmi_psu_input_joules_total counter
ipmi_psu_input_joules_total{psu="1"} 0
# HELP ipmi_psu_input_volts Voltage at a power supply's input.
# TYPE ipmi_psu_input_volts gauge
ipmi_psu_input_volts{psu="1"} 113.75
# HELP ipmi_psu_input_watts Power a power supply draws at its input, in watts.
# TYPE ipmi_psu_input_watts gauge
ipmi_psu_input_watts{psu="1"} 153
# HELP ipmi_psu_output_amperes Current a power supply delivers on its main output, in amperes.
# TYPE ipmi_psu_output_amperes gauge
ipmi_psu_output_amperes{psu="1"} 10.515625
# HELP ipmi_psu_output_amperes_warning_limit Output current at which a power supply warns that it is overloaded, in amperes.
# TYPE ipmi_psu_output_amperes_warning_limit gauge
ipmi_psu_output_amperes_warning_limit{psu="1"} 98
# HELP ipmi_psu_output_joules_total Energy a power supply has delivered at its output since the exporter first read it, in joules.
# TYPE ipmi_psu_output_joules_total counter
ipmi_psu_output_joules_total{psu="1"} 0
# HELP ipmi_psu_output_volts Voltage of a power supply's main output.
# TYPE ipmi_psu_output_volts gauge
ipmi_psu_output_volts{psu="1"} 12.2734375
# HELP ipmi_psu_output_watts Power a power supply delivers at its output, in watts.
# TYPE ipmi_psu_output_watts gauge
ipmi_psu_output_watts{psu="1"} 130
# HELP ipmi_psu_rated_ambient_celsius_max Warmest surroundings a power supply is built for, in degrees Celsius.
# TYPE ipmi_psu_rated_ambient_celsius_max gauge
ipmi_psu_rated_ambient_celsius_max{psu="1"} 50
# HELP ipmi_psu_rated_ambient_celsius_min Coldest surroundings a power supply is built for, in degrees Celsius.
# TYPE ipmi_psu_rated_ambient_celsius_min gauge
ipmi_psu_rated_ambient_celsius_min{psu="1"} 0
# HELP ipmi_psu_rated_input_volts_max Highest input voltage a power supply is built for.
# TYPE ipmi_psu_rated_input_volts_max gauge
ipmi_psu_rated_input_volts_max{psu="1"} 264
# HELP ipmi_psu_rated_input_volts_min Lowest input voltage a power supply is built for.
# TYPE ipmi_psu_rated_input_volts_min gauge
ipmi_psu_rated_input_volts_min{psu="1"} 90
# HELP ipmi_psu_rated_input_watts Most power a power supply is built to draw at its input, in watts.
# TYPE ipmi_psu_rated_input_watts gauge
ipmi_psu_rated_input_watts{psu="1"} 1340
# HELP ipmi_psu_rated_output_amperes Most current a power supply is built to deliver on its main output, in amperes.
# TYPE ipmi_psu_rated_output_amperes gauge
ipmi_psu_rated_output_amperes{psu="1"} 83
# HELP ipmi_psu_rated_output_watts Most power a power supply is built to deliver at its output, in watts.
# TYPE ipmi_psu_rated_output_watts gauge
ipmi_psu_rated_output_watts{psu="1"} 1000
# HELP ipmi_psu_rated_temperature_celsius Highest temperature a sensor inside a power supply is built for, in degrees Celsius.
# TYPE ipmi_psu_rated_temperature_celsius gauge
ipmi_psu_rated_temperature_celsius{psu="1",sensor="1"} 50
ipmi_psu_rated_temperature_celsius{psu="1",sensor="2"} 110
# HELP ipmi_psu_temperature_celsius Temperature inside a power supply, in degrees Celsius.
# TYPE ipmi_psu_temperature_celsius gauge
ipmi_psu_temperature_celsius{psu="1",sensor="1"} 42
ipmi_psu_temperature_celsius{psu="1",sensor="2"} 48
ipmi_psu_temperature_celsius{psu="1",sensor="3"} 48
# HELP ipmi_psu_temperature_warning_limit_celsius Temperature at which a power supply warns that it is too hot, in degrees Celsius.
# TYPE ipmi_psu_temperature_warning_limit_celsius gauge
ipmi_psu_temperature_warning_limit_celsius{psu="1"} 105
# HELP ipmi_up '1' if a scrape of the IPMI device was successful, '0' otherwise.
# TYPE ipmi_up gauge
ipmi_up{collector="pmbus"} 1
`

var pmbusMetricNames = []string{
	"ipmi_psu_fan_speed_rpm", "ipmi_psu_info", "ipmi_psu_input_amperes", "ipmi_psu_input_joules_total", "ipmi_psu_input_volts", "ipmi_psu_input_watts",
	"ipmi_psu_output_amperes", "ipmi_psu_output_joules_total", "ipmi_psu_output_volts", "ipmi_psu_output_watts", "ipmi_psu_temperature_celsius", "ipmi_up",
	"ipmi_psu_output_amperes_warning_limit", "ipmi_psu_rated_ambient_celsius_max", "ipmi_psu_rated_ambient_celsius_min", "ipmi_psu_rated_input_volts_max", "ipmi_psu_rated_input_volts_min",
	"ipmi_psu_rated_input_watts", "ipmi_psu_rated_output_amperes", "ipmi_psu_rated_output_watts", "ipmi_psu_rated_temperature_celsius", "ipmi_psu_temperature_warning_limit_celsius",
}

// pmbusTestFaults is how many status flags the one supply that answers reports.
const pmbusTestFaults = 59

// pmbusTestCollector is the exporter's collector for a module running pmbus.
func pmbusTestCollector(t *testing.T, target string, config IPMIConfig, native bool) metaCollector {
	t.Helper()

	oldLogger, oldNative := logger, *nativeIPMI
	t.Cleanup(func() { logger, *nativeIPMI = oldLogger, oldNative })
	logger, *nativeIPMI = slog.New(slog.DiscardHandler), native

	// Nothing is remembered from another test, and the clock only moves when pmbusTestWait moves it.
	pmbusFacts.Lock()
	clear(pmbusFacts.supplies)
	pmbusFacts.Unlock()

	oldNow, now := pmbusNow, time.Now()
	t.Cleanup(func() { pmbusNow = oldNow })
	pmbusNow = func() time.Time { return now.Add(pmbusTestWaited) }
	pmbusTestWaited = 0

	config.Collectors = []CollectorName{PMBusCollectorName}
	config.PowerSupplies = pmbusTestSupplies
	config.PowerSupplyInfo = true
	return metaCollector{target: target, module: "test", config: &SafeConfig{C: &Config{Modules: map[string]IPMIConfig{"test": config}}}}
}

// pmbusTestWaited is how far the test clock has been moved on.
var pmbusTestWaited time.Duration

// pmbusTestScrapes are three scrapes in a row and what each should do: the first asks for the facts and learns how long each text is, the
// second, late enough to ask again, reads the text, and the third reports it all without asking.
var pmbusTestScrapes = []struct {
	wait  time.Duration
	reads int
	info  bool
}{
	{0, len(pmbusReads) + len(pmbusRatingReads) + len(pmbusFactReads) + len(pmbusInfoReads), false},
	{2 * pmbusFactsRetry, len(pmbusReads) + len(pmbusRatingReads) + len(pmbusFactReads) + len(pmbusInfoReads), true},
	{0, len(pmbusReads), true},
}

// pmbusTestExpected is what a scrape reports, with or without the text.
func pmbusTestExpected(info bool) string {
	if info {
		return pmbusExpected
	}
	return strings.Replace(pmbusExpected, pmbusExpectedInfo, "", 1)
}

func TestPMBusCollector(t *testing.T) {
	// A stand-in for ipmi-raw. It needs the custom args.
	var cases strings.Builder
	for command, answer := range pmbusTestAnswers {
		fmt.Fprintf(&cases, "\t\"0x%02x 0x%02x\") echo \"rcvd: 52 00 % X \" ;;\n", command, len(answer), answer)
		if len(answer) > 1 {
			fmt.Fprintf(&cases, "\t\"0x%02x 0x01\") echo \"rcvd: 52 00 %02X \" ;;\n", command, answer[0])
		}
	}
	dir := t.TempDir()
	asked := filepath.Join(dir, "asked")
	script := `#!/bin/sh
[ "$1" = "--custom" ] || exit 1
while read -r lun netfn cmd bus address length command; do
	echo "$command" >> "` + asked + `"
	if [ "$lun $netfn $cmd $bus $address" != "0x00 0x06 0x52 0x03 0x78" ]; then
		echo "rcvd: 52 83 "
		continue
	fi
	case "$command $length" in
` + cases.String() + `	*) echo "rcvd: 52 C1 " ;;
	esac
done
`
	if err := os.WriteFile(filepath.Join(dir, "ipmi-raw"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	oldPath := *executablesPath
	t.Cleanup(func() { *executablesPath = oldPath })
	*executablesPath = dir

	c := pmbusTestCollector(t, targetLocal, IPMIConfig{CustomArgs: map[CollectorName][]string{PMBusCollectorName: {"--custom"}}}, false)

	for _, scrape := range pmbusTestScrapes {
		pmbusTestWaited += scrape.wait
		if err := os.RemoveAll(asked); err != nil {
			t.Fatal(err)
		}

		if err := testutil.CollectAndCompare(c, strings.NewReader(pmbusTestExpected(scrape.info)), pmbusMetricNames...); err != nil {
			t.Error(err)
		}

		lines, err := os.ReadFile(asked)
		if err != nil {
			t.Fatal(err)
		}
		if got, want := bytes.Count(lines, []byte("\n")), len(pmbusTestSupplies)*scrape.reads; got != want {
			t.Errorf("asked %d things, want %d", got, want)
		}
	}

	if got := testutil.CollectAndCount(c, "ipmi_psu_fault"); got != pmbusTestFaults {
		t.Errorf("got %d status flags, want %d", got, pmbusTestFaults)
	}

	// Without power_supply_info only the two ratings the energy totals need are asked for, and nothing that never changes is reported.
	c = pmbusTestCollector(t, targetLocal, IPMIConfig{CustomArgs: map[CollectorName][]string{PMBusCollectorName: {"--custom"}}}, false)
	c.config.C.Modules["test"] = func() IPMIConfig { config := c.config.C.Modules["test"]; config.PowerSupplyInfo = false; return config }()
	if err := os.RemoveAll(asked); err != nil {
		t.Fatal(err)
	}

	if got := testutil.CollectAndCount(c, "ipmi_psu_info", "ipmi_psu_rated_input_watts", "ipmi_psu_rated_output_amperes", "ipmi_psu_temperature_warning_limit_celsius"); got != 0 {
		t.Errorf("got %d metrics that never change, want none", got)
	}
	if got := testutil.CollectAndCount(c, "ipmi_psu_input_joules_total"); got != 1 {
		t.Errorf("got %d energy totals, want 1", got)
	}

	lines, err := os.ReadFile(asked)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := bytes.Count(lines, []byte("\n")), len(pmbusTestSupplies)*(2*len(pmbusReads)+len(pmbusRatingReads)); got != want {
		t.Errorf("asked %d things, want %d", got, want)
	}
}

func TestPMBusNativeCollector(t *testing.T) {
	// A simulated BMC with the same power supplies.
	b := bmc.New(bmc.DeviceInfo{DeviceID: 1, IPMIVersion: 0x20}, [16]byte{}, mock.New(), bmc.WithClock(clock.Real))
	user, err := b.Users.Add(2, "admin")
	if err != nil {
		t.Fatal(err)
	}
	user.SetPassword([]byte("secret"))
	user.Enabled = true
	user.ChannelAccess[1] = bmc.UserChannelAccess{MaxPrivilege: bmc.PrivilegeLevelAdministrator, Enabled: true}

	reg := handlers.NewRegistry()
	handlers.RegisterAllHandlers(reg)
	reg.RegisterFunc(ipmitypes.Command{ID: 0x52, NetFn: ipmitypes.NetFnAppRequest}, func(_ context.Context, _ *handlers.HandlerContext, data []byte) ([]byte, ipmitypes.CompletionCode, error) {
		if len(data) != 4 || data[0] != 0x03 || data[1] != 0x78 {
			return nil, ipmitypes.CompletionCode(0x83), nil
		}
		answer, ok := pmbusTestAnswer(data[3], data[2])
		if !ok {
			return nil, ipmitypes.CodeInvalidCommand, nil
		}
		return answer, ipmitypes.CodeOK, nil
	})

	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = server.NewServer(b, udp.Wrap(conn), server.WithHandlerRegistry(reg)).Serve(ctx) }()

	c := pmbusTestCollector(t, conn.LocalAddr().String(), IPMIConfig{User: "admin", Password: "secret"}, true)
	for _, scrape := range pmbusTestScrapes {
		pmbusTestWaited += scrape.wait
		if err := testutil.CollectAndCompare(c, strings.NewReader(pmbusTestExpected(scrape.info)), pmbusMetricNames...); err != nil {
			t.Error(err)
		}
	}
	if got := testutil.CollectAndCount(c, "ipmi_psu_fault"); got != pmbusTestFaults {
		t.Errorf("got %d status flags, want %d", got, pmbusTestFaults)
	}
}

// TestPMBusFaults: each status bit is reported under its own name, and a status the supply doesn't keep is left out.
func TestPMBusFaults(t *testing.T) {
	answers := map[uint8][]byte{pmbusStatusWord: {0x42, 0x28}, pmbusStatusInput: {0x18}, pmbusStatusTemp: {0xff}}
	ch := make(chan prometheus.Metric, 100)
	collectPowerSupply(ch, "shelf", "1", PowerSupplyConfig{}, answers, nil, false)
	close(ch)

	var raised []string
	count := 0
	for m := range ch {
		var d dto.Metric
		if err := m.Write(&d); err != nil {
			t.Fatal(err)
		}

		labels := map[string]string{}
		for _, l := range d.GetLabel() {
			labels[l.GetName()] = l.GetValue()
		}
		count++
		if d.GetGauge().GetValue() == 1 {
			raised = append(raised, labels["group"]+"/"+labels["fault"])
		}
	}

	if want := []string{"summary/input", "summary/power_not_good", "summary/off", "summary/comms", "input/undervoltage_fault", "input/off_for_low_voltage"}; !slices.Equal(raised, want) {
		t.Errorf("raised %v, want %v", raised, want)
	}
	if count != 24 {
		t.Errorf("got %d status flags, want 24", count)
	}
}

func TestPowerSuppliesConfig(t *testing.T) {
	var c Config
	config := "modules:\n  shelf:\n    collectors: [pmbus]\n    power_supplies:\n    - bus: 0x03\n      address: 0x78\n    - name: rear\n      bus: 0x03\n      address: 0x7a\n"
	if err := yaml.Unmarshal([]byte(config), &c); err != nil {
		t.Fatal(err)
	}

	want := []PowerSupplyConfig{{Bus: 0x03, Address: 0x78}, {Name: "rear", Bus: 0x03, Address: 0x7a}}
	if got := c.Modules["shelf"].PowerSupplies; !slices.Equal(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

// TestPMBusEnergy: joules add up across readings, whatever the supply's own totals do in between.
func TestPMBusEnergy(t *testing.T) {
	type step struct {
		after     time.Duration
		total     uint16
		rollovers uint8
		samples   uint32
		rating    float64
		want      float64
		absent    bool
	}

	for name, steps := range map[string][]step{
		"two readings":             {{0, 14218, 167, 5564204, 1340, 0, false}, {5 * time.Second, 21840, 167, 5564290, 1340, 7622.0 / 86 * 5, false}},
		"keeps adding":             {{0, 1000, 5, 1000, 1340, 0, false}, {10 * time.Second, 4000, 5, 1100, 1340, 300, false}, {10 * time.Second, 7000, 5, 1200, 1340, 600, false}},
		"total starts over":        {{0, 30000, 10, 1000, 1340, 0, false}, {10 * time.Second, 233, 11, 1100, 1340, 300, false}},
		"rollovers start over":     {{0, 30000, 255, 1000, 1340, 0, false}, {10 * time.Second, 233, 0, 1100, 1340, 300, false}},
		"samples start over":       {{0, 1000, 5, 16777200, 1340, 0, false}, {10 * time.Second, 4000, 5, 84, 1340, 300, false}},
		"no new samples":           {{0, 1000, 5, 1000, 1340, 0, false}, {10 * time.Second, 1000, 5, 1000, 1340, 0, false}, {10 * time.Second, 4000, 5, 1100, 1340, 600, false}},
		"older reading":            {{0, 4000, 5, 1100, 1340, 0, false}, {10 * time.Second, 1000, 5, 1000, 1340, 0, false}, {10 * time.Second, 7000, 5, 1200, 1340, 600, false}},
		"long gap starts afresh":   {{0, 1000, 5, 1000, 1340, 0, false}, {11 * time.Minute, 4000, 5, 1100, 1340, 0, false}, {10 * time.Second, 7000, 5, 1200, 1340, 300, false}},
		"too many samples to tell": {{0, 1000, 5, 1000, 1340, 0, false}, {time.Minute, 4000, 5, 8000, 1340, 0, false}, {10 * time.Second, 7000, 5, 8100, 1340, 300, false}},
		"rating missed once":       {{0, 1000, 5, 1000, 1340, 0, false}, {10 * time.Second, 4000, 5, 1100, 0, 300, false}},
		"no rating yet":            {{0, 1000, 5, 1000, 0, 0, true}, {10 * time.Second, 4000, 5, 1100, -0.5, 0, true}, {10 * time.Second, 7000, 5, 1200, 1340, 0, false}},
	} {
		t.Run(name, func(t *testing.T) {
			now := time.Unix(1700000000, 0)
			oldNow := pmbusNow
			t.Cleanup(func() { pmbusNow = oldNow })
			pmbusNow = func() time.Time { return now }

			meters := pmbusEnergyMeters{meters: map[pmbusEnergyKey]*pmbusEnergyMeter{}}
			for i, s := range steps {
				now = now.Add(s.after)

				reading, ok := pmbusEnergyReadingFrom([]byte{6, byte(s.total), byte(s.total >> 8), s.rollovers, byte(s.samples), byte(s.samples >> 8), byte(s.samples >> 16)})
				if !ok {
					t.Fatalf("step %d: reading not understood", i)
				}

				got, ok := meters.add(pmbusEnergyKey{host: "test", bus: 0x03, address: 0x78, command: pmbusReadEin}, reading, s.rating)
				if ok == s.absent || math.Abs(got-s.want) > 1e-9 {
					t.Errorf("step %d: got %v joules (reported %v), want %v (reported %v)", i, got, ok, s.want, !s.absent)
				}
			}
		})
	}

	// Not a count of six bytes, and a total that isn't plain watts.
	for _, answer := range [][]byte{{0x04, 0x8a, 0x37, 0xa7, 0x2c, 0xe7, 0x54}, {0x06, 0x8a, 0xf2, 0xa7, 0x2c, 0xe7, 0x54}, {0x06, 0x8a}} {
		if _, ok := pmbusEnergyReadingFrom(answer); ok {
			t.Errorf("answer % x should not be understood", answer)
		}
	}
}
