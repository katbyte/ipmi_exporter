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
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/prometheus-community/ipmi_exporter/freeipmi"
)

const (
	PMBusCollectorName CollectorName = "pmbus"
)

// What the collector asks each power supply for.
const (
	pmbusVoutMode     = 0x20
	pmbusStatusWord   = 0x79
	pmbusStatusVout   = 0x7a
	pmbusStatusIout   = 0x7b
	pmbusStatusInput  = 0x7c
	pmbusStatusTemp   = 0x7d
	pmbusStatusCml    = 0x7e
	pmbusStatusFans12 = 0x81
	pmbusReadEin      = 0x86
	pmbusReadEout     = 0x87
	pmbusReadVin      = 0x88
	pmbusReadIin      = 0x89
	pmbusReadVout     = 0x8b
	pmbusReadIout     = 0x8c
	pmbusReadTemp1    = 0x8d
	pmbusReadTemp2    = 0x8e
	pmbusReadTemp3    = 0x8f
	pmbusReadFan1     = 0x90
	pmbusReadPout     = 0x96
	pmbusReadPin      = 0x97
	pmbusMfrPinMax    = 0xa3
	pmbusMfrPoutMax   = 0xa7
	pmbusMfrID        = 0x99
	pmbusMfrModel     = 0x9a
	pmbusMfrSerial    = 0x9e
)

// pmbusRead is one question for a power supply and the size of its answer.
type pmbusRead struct {
	command uint8
	length  uint8
}

// pmbusReads are asked of every power supply, in this order.
var pmbusReads = []pmbusRead{
	{pmbusVoutMode, 1},
	{pmbusReadVin, 2},
	{pmbusReadIin, 2},
	{pmbusReadVout, 2},
	{pmbusReadIout, 2},
	{pmbusReadTemp1, 2},
	{pmbusReadTemp2, 2},
	{pmbusReadTemp3, 2},
	{pmbusReadFan1, 2},
	{pmbusReadPout, 2},
	{pmbusReadPin, 2},
	{pmbusReadEin, 7},
	{pmbusReadEout, 7},
	{pmbusMfrPinMax, 2},
	{pmbusMfrPoutMax, 2},
	{pmbusStatusWord, 2},
	{pmbusStatusVout, 1},
	{pmbusStatusIout, 1},
	{pmbusStatusInput, 1},
	{pmbusStatusTemp, 1},
	{pmbusStatusCml, 1},
	{pmbusStatusFans12, 1},
}

// pmbusInfoReads are only asked with power_supply_info on.
var pmbusInfoReads = []pmbusRead{
	{pmbusMfrID, 32},
	{pmbusMfrModel, 32},
	{pmbusMfrSerial, 32},
}

// pmbusReadsFor is what the module asks each power supply.
func pmbusReadsFor(config IPMIConfig) []pmbusRead {
	if config.PowerSupplyInfo {
		return append(slices.Clone(pmbusReads), pmbusInfoReads...)
	}
	return pmbusReads
}

var (
	psuInputWattsDesc = prometheus.NewDesc(
		prometheus.BuildFQName(namespace, "psu", "input_watts"),
		"Power a power supply draws at its input, in watts.",
		[]string{"psu"},
		nil,
	)

	psuOutputWattsDesc = prometheus.NewDesc(
		prometheus.BuildFQName(namespace, "psu", "output_watts"),
		"Power a power supply delivers at its output, in watts.",
		[]string{"psu"},
		nil,
	)

	psuInputJoulesDesc = prometheus.NewDesc(
		prometheus.BuildFQName(namespace, "psu", "input_joules_total"),
		"Energy a power supply has drawn at its input since the exporter first read it, in joules.",
		[]string{"psu"},
		nil,
	)

	psuOutputJoulesDesc = prometheus.NewDesc(
		prometheus.BuildFQName(namespace, "psu", "output_joules_total"),
		"Energy a power supply has delivered at its output since the exporter first read it, in joules.",
		[]string{"psu"},
		nil,
	)

	psuInputVoltsDesc = prometheus.NewDesc(
		prometheus.BuildFQName(namespace, "psu", "input_volts"),
		"Voltage at a power supply's input.",
		[]string{"psu"},
		nil,
	)

	psuInputAmperesDesc = prometheus.NewDesc(
		prometheus.BuildFQName(namespace, "psu", "input_amperes"),
		"Current a power supply draws at its input, in amperes.",
		[]string{"psu"},
		nil,
	)

	psuOutputVoltsDesc = prometheus.NewDesc(
		prometheus.BuildFQName(namespace, "psu", "output_volts"),
		"Voltage of a power supply's main output.",
		[]string{"psu"},
		nil,
	)

	psuOutputAmperesDesc = prometheus.NewDesc(
		prometheus.BuildFQName(namespace, "psu", "output_amperes"),
		"Current a power supply delivers on its main output, in amperes.",
		[]string{"psu"},
		nil,
	)

	psuTemperatureDesc = prometheus.NewDesc(
		prometheus.BuildFQName(namespace, "psu", "temperature_celsius"),
		"Temperature inside a power supply, in degrees Celsius.",
		[]string{"psu", "sensor"},
		nil,
	)

	psuFanSpeedDesc = prometheus.NewDesc(
		prometheus.BuildFQName(namespace, "psu", "fan_speed_rpm"),
		"Speed of a power supply's fan in rotations per minute.",
		[]string{"psu"},
		nil,
	)

	psuFaultDesc = prometheus.NewDesc(
		prometheus.BuildFQName(namespace, "psu", "fault"),
		"Whether a power supply is raising a fault, a warning or another status flag (1=raised, 0=clear).",
		[]string{"psu", "group", "fault"},
		nil,
	)

	psuInfoDesc = prometheus.NewDesc(
		prometheus.BuildFQName(namespace, "psu", "info"),
		"Constant metric with value '1' naming a power supply's maker, model and serial number.",
		[]string{"psu", "manufacturer", "model", "serial"},
		nil,
	)
)

// pmbusFaultGroup is one of a power supply's status answers and what each of its bits means, from the top bit down. A bit with no name is not
// reported.
type pmbusFaultGroup struct {
	command uint8
	group   string
	faults  []string
}

var pmbusFaultGroups = []pmbusFaultGroup{
	{pmbusStatusWord, "summary", []string{"output_volts", "output_amps", "input", "maker_specific", "power_not_good", "fans", "other", "unknown", "busy", "off", "output_overvoltage", "output_overcurrent", "input_undervoltage", "temperature", "comms", "none_of_the_above"}},
	{pmbusStatusVout, "output_volts", []string{"overvoltage_fault", "overvoltage_warning", "undervoltage_warning", "undervoltage_fault", "max_warning", "slow_to_start_fault", "slow_to_stop_warning", "tracking_error"}},
	{pmbusStatusIout, "output_amps", []string{"overcurrent_fault", "overcurrent_low_voltage_fault", "overcurrent_warning", "undercurrent_fault", "current_share_fault", "power_limiting", "overpower_fault", "overpower_warning"}},
	{pmbusStatusInput, "input", []string{"overvoltage_fault", "overvoltage_warning", "undervoltage_warning", "undervoltage_fault", "off_for_low_voltage", "overcurrent_fault", "overcurrent_warning", "overpower_warning"}},
	{pmbusStatusTemp, "temperature", []string{"too_hot_fault", "too_hot_warning", "too_cold_warning", "too_cold_fault", "", "", "", ""}},
	{pmbusStatusCml, "comms", []string{"unsupported_command", "unsupported_data", "checksum_failed", "memory_fault", "processor_fault", "", "other_comms_fault", "other_memory_or_logic_fault"}},
	{pmbusStatusFans12, "fans", []string{"fan1_fault", "fan2_fault", "fan1_warning", "fan2_warning", "fan1_speed_overridden", "fan2_speed_overridden", "airflow_fault", "airflow_warning"}},
}

type PMBusCollector struct{}

func (c PMBusCollector) Name() CollectorName {
	return PMBusCollectorName
}

func (c PMBusCollector) Cmd() string {
	return "ipmi-raw"
}

func (c PMBusCollector) Args() []string {
	// ipmi-raw takes its requests from Input instead.
	return []string{}
}

// Input asks every power supply for its readings in one go.
func (c PMBusCollector) Input(target ipmiTarget) []byte {
	var b strings.Builder
	for _, ps := range target.config.PowerSupplies {
		for _, r := range pmbusReadsFor(target.config) {
			fmt.Fprintf(&b, "0x00 0x06 0x52 0x%02x 0x%02x 0x%02x 0x%02x\n", ps.Bus, ps.Address, r.length, r.command)
		}
	}
	return []byte(b.String())
}

func (c PMBusCollector) Collect(result freeipmi.Result, ch chan<- prometheus.Metric, target ipmiTarget) (int, error) {
	supplies := target.config.PowerSupplies
	if len(supplies) == 0 {
		logger.Error("No power supplies configured", "target", targetName(target.host))
		return 0, fmt.Errorf("no power supplies configured")
	}

	responses, err := freeipmi.GetRawResponses(result)
	if err != nil {
		logger.Error("Failed to collect power supply data", "target", targetName(target.host), "error", err)
		return 0, err
	}
	reads := pmbusReadsFor(target.config)
	if len(responses) != len(supplies)*len(reads) {
		logger.Error("Unexpected number of raw responses", "target", targetName(target.host), "responses", len(responses))
		return 0, fmt.Errorf("unexpected number of raw responses: %d", len(responses))
	}

	answered := false
	for i, ps := range supplies {
		answers := map[uint8][]byte{}
		for j, r := range reads {
			octets := responses[i*len(reads)+j]
			if len(octets) != int(r.length)+2 || octets[1] != "00" {
				logger.Debug("Power supply did not answer", "target", targetName(target.host), "psu", pmbusName(i, ps), "command", r.command, "octets", octets)
				continue
			}
			data := make([]byte, 0, r.length)
			for _, o := range octets[2:] {
				v, err := strconv.ParseUint(o, 16, 8)
				if err != nil {
					return 0, fmt.Errorf("unexpected octet in raw response: %s", o)
				}
				data = append(data, uint8(v))
			}
			answers[r.command] = data
		}
		if collectPowerSupply(ch, target.host, pmbusName(i, ps), ps, answers) {
			answered = true
		}
	}
	if !answered {
		logger.Error("No power supply answered", "target", targetName(target.host))
		return 0, fmt.Errorf("no power supply answered")
	}

	return 1, nil
}

// A power supply keeps a running total of the watts it has sampled, and of how many samples that is. The total starts over past 32767 and
// counts each time it does in one byte; the samples are counted in three.
const (
	pmbusEnergyWrap = 256 * 32767
	pmbusSampleWrap = 1 << 24
)

// pmbusEnergyMaxGap is the longest two readings may be apart and still be compared, whatever the supply says in between.
const pmbusEnergyMaxGap = 10 * time.Minute

// pmbusNow is the clock the energy totals are timed with. A variable so tests can set it.
var pmbusNow = time.Now

// pmbusEnergy is the one place energy totals are kept between scrapes, for every target.
var pmbusEnergy = pmbusEnergyMeters{meters: map[pmbusEnergyKey]*pmbusEnergyMeter{}}

// pmbusEnergyKey names one energy total: a supply's input or its output.
type pmbusEnergyKey struct {
	host    string
	bus     uint8
	address uint8
	command uint8
}

// pmbusEnergyReading is a power supply's running totals at one moment.
type pmbusEnergyReading struct {
	watts   uint32
	samples uint32
}

// pmbusEnergyMeter is the last reading of one total, the most watts its supply is rated for, and the joules counted so far.
type pmbusEnergyMeter struct {
	last   pmbusEnergyReading
	at     time.Time
	rating float64
	joules float64
}

type pmbusEnergyMeters struct {
	sync.Mutex
	meters map[pmbusEnergyKey]*pmbusEnergyMeter
}

// add takes a new reading of a total and returns its joules so far. The supply's totals wrap too often to hand on as they are, so the
// average watts between two readings, times the seconds between them, is added up here instead. rating is the most watts the supply is
// rated for, or zero when it didn't say this time; until it has said, there is nothing to report.
func (m *pmbusEnergyMeters) add(key pmbusEnergyKey, reading pmbusEnergyReading, rating float64) (float64, bool) {
	m.Lock()
	defer m.Unlock()

	now := pmbusNow()
	meter, ok := m.meters[key]
	if !ok {
		meter = &pmbusEnergyMeter{}
		m.meters[key] = meter
	}

	if rating > 0 {
		meter.rating = rating
	}
	if meter.rating <= 0 {
		return 0, false
	}

	// No new samples, or a reading older than the last one: two scrapes can finish out of order.
	elapsed := now.Sub(meter.at)
	samples := (reading.samples - meter.last.samples) % pmbusSampleWrap
	if ok && elapsed <= pmbusEnergyMaxGap && (samples == 0 || samples >= pmbusSampleWrap/2 || elapsed <= 0) {
		return meter.joules, true
	}

	// Only count when the total cannot have wrapped unseen, which is as many samples as it takes at full power. Otherwise start from here.
	if ok && elapsed <= pmbusEnergyMaxGap && float64(samples)*meter.rating < pmbusEnergyWrap {
		watts := (reading.watts + pmbusEnergyWrap - meter.last.watts) % pmbusEnergyWrap
		meter.joules += float64(watts) / float64(samples) * elapsed.Seconds()
	}
	meter.last, meter.at = reading, now

	return meter.joules, true
}

// pmbusEnergyReadingFrom reads a supply's answer to an energy question. Supplies that count in some other way than plain watts are left
// out: their total has its top bit set.
func pmbusEnergyReadingFrom(b []byte) (pmbusEnergyReading, bool) {
	if len(b) != 7 || b[0] != 6 || b[2]&0x80 != 0 {
		return pmbusEnergyReading{}, false
	}

	total := uint32(b[1]) | uint32(b[2])<<8
	return pmbusEnergyReading{watts: uint32(b[3])*32767 + total, samples: uint32(b[4]) | uint32(b[5])<<8 | uint32(b[6])<<16}, true
}

// pmbusValue is a reading from its two-byte word: a signed power of two in the top 5 bits, a signed value in the rest.
func pmbusValue(b []byte) (float64, bool) {
	if len(b) != 2 {
		return 0, false
	}

	word := uint16(b[0]) | uint16(b[1])<<8
	exponent := int(word >> 11)
	if exponent > 15 {
		exponent -= 32
	}
	mantissa := int(word & 0x7ff)
	if mantissa > 1023 {
		mantissa -= 2048
	}
	return math.Ldexp(float64(mantissa), exponent), true
}

// pmbusName is a power supply's label: its name, or its place in the list.
func pmbusName(i int, ps PowerSupplyConfig) string {
	if ps.Name != "" {
		return ps.Name
	}
	return strconv.Itoa(i + 1)
}

// pmbusOffered says whether a supply gave a real two-byte answer. One that doesn't offer a reading answers with all ones.
func pmbusOffered(b []byte) bool {
	return len(b) == 2 && (b[0] != 0xff || b[1] != 0xff)
}

// collectPowerSupply reports what one power supply answered, and says whether
// it answered anything.
func collectPowerSupply(ch chan<- prometheus.Metric, host, name string, ps PowerSupplyConfig, answers map[uint8][]byte) bool {
	reported := false
	gauge := func(desc *prometheus.Desc, value float64, labels ...string) {
		ch <- prometheus.MustNewConstMetric(desc, prometheus.GaugeValue, value, append([]string{name}, labels...)...)
		reported = true
	}

	for _, r := range []struct {
		command uint8
		desc    *prometheus.Desc
		labels  []string
	}{
		{pmbusReadPin, psuInputWattsDesc, nil},
		{pmbusReadPout, psuOutputWattsDesc, nil},
		{pmbusReadVin, psuInputVoltsDesc, nil},
		{pmbusReadIin, psuInputAmperesDesc, nil},
		{pmbusReadIout, psuOutputAmperesDesc, nil},
		{pmbusReadTemp1, psuTemperatureDesc, []string{"1"}},
		{pmbusReadTemp2, psuTemperatureDesc, []string{"2"}},
		{pmbusReadFan1, psuFanSpeedDesc, nil},
	} {
		if value, ok := pmbusValue(answers[r.command]); ok {
			gauge(r.desc, value, r.labels...)
		}
	}

	// Not every supply has a third temperature.
	if value, ok := pmbusValue(answers[pmbusReadTemp3]); ok && pmbusOffered(answers[pmbusReadTemp3]) {
		gauge(psuTemperatureDesc, value, "3")
	}

	// The output voltage is an unsigned word, scaled by a power of two the
	// supply gives separately. Supplies that scale it some other way are skipped.
	if mode, vout := answers[pmbusVoutMode], answers[pmbusReadVout]; len(mode) == 1 && len(vout) == 2 && mode[0]>>5 == 0 {
		exponent := int(mode[0] & 0x1f)
		if exponent > 15 {
			exponent -= 32
		}
		gauge(psuOutputVoltsDesc, math.Ldexp(float64(uint16(vout[0])|uint16(vout[1])<<8), exponent))
	}

	for _, r := range []struct {
		command uint8
		rating  uint8
		desc    *prometheus.Desc
	}{
		{pmbusReadEin, pmbusMfrPinMax, psuInputJoulesDesc},
		{pmbusReadEout, pmbusMfrPoutMax, psuOutputJoulesDesc},
	} {
		reading, ok := pmbusEnergyReadingFrom(answers[r.command])
		if !ok {
			continue
		}

		// A supply that leaves its rating out answers with all ones, which reads as below zero.
		rating, _ := pmbusValue(answers[r.rating])
		if joules, ok := pmbusEnergy.add(pmbusEnergyKey{host, ps.Bus, ps.Address, r.command}, reading, rating); ok {
			ch <- prometheus.MustNewConstMetric(r.desc, prometheus.CounterValue, joules, name)
			reported = true
		}
	}

	// A status answer of all ones is a supply that doesn't keep that status.
	for _, g := range pmbusFaultGroups {
		b := answers[g.command]
		if len(b)*8 != len(g.faults) || !slices.ContainsFunc(b, func(v byte) bool { return v != 0xff }) {
			continue
		}

		// The first byte holds the low bits.
		var status uint16
		for i, v := range b {
			status |= uint16(v) << (8 * i)
		}
		for i, fault := range g.faults {
			if fault != "" {
				gauge(psuFaultDesc, float64(status>>(len(g.faults)-1-i)&1), g.group, fault)
			}
		}
	}

	// Only with all three, so the labels don't change from scrape to scrape.
	var info []string
	for _, command := range []uint8{pmbusMfrID, pmbusMfrModel, pmbusMfrSerial} {
		// A length byte, then the text, then padding.
		b := answers[command]
		if len(b) == 0 || int(b[0]) >= len(b) {
			break
		}
		text := strings.TrimRight(string(b[1:1+int(b[0])]), " \x00")
		if strings.ContainsFunc(text, func(r rune) bool { return r < 0x20 || r > 0x7e }) {
			break
		}
		info = append(info, text)
	}
	if len(info) == 3 {
		gauge(psuInfoDesc, 1, info...)
	}

	return reported
}
