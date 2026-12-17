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
	"maps"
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
	pmbusCapability      = 0x19
	pmbusVoutMode        = 0x20
	pmbusFanConfig12     = 0x3a
	pmbusIoutOcWarnLimit = 0x4a
	pmbusOtWarnLimit     = 0x51
	pmbusStatusWord      = 0x79
	pmbusStatusVout      = 0x7a
	pmbusStatusIout      = 0x7b
	pmbusStatusInput     = 0x7c
	pmbusStatusTemp      = 0x7d
	pmbusStatusCml       = 0x7e
	pmbusStatusFans12    = 0x81
	pmbusReadEin         = 0x86
	pmbusReadEout        = 0x87
	pmbusReadVin         = 0x88
	pmbusReadIin         = 0x89
	pmbusReadVout        = 0x8b
	pmbusReadIout        = 0x8c
	pmbusReadTemp1       = 0x8d
	pmbusReadTemp2       = 0x8e
	pmbusReadTemp3       = 0x8f
	pmbusReadFan1        = 0x90
	pmbusReadPout        = 0x96
	pmbusReadPin         = 0x97
	pmbusRevision        = 0x98
	pmbusMfrID           = 0x99
	pmbusMfrModel        = 0x9a
	pmbusMfrRevision     = 0x9b
	pmbusMfrSerial       = 0x9e
	pmbusMfrVinMin       = 0xa0
	pmbusMfrVinMax       = 0xa1
	pmbusMfrPinMax       = 0xa3
	pmbusMfrIoutMax      = 0xa6
	pmbusMfrPoutMax      = 0xa7
	pmbusMfrTambientMax  = 0xa8
	pmbusMfrTambientMin  = 0xa9
	pmbusMfrMaxTemp1     = 0xc0
	pmbusMfrMaxTemp2     = 0xc1
)

// pmbusRead is one question for a power supply and the size of its answer.
type pmbusRead struct {
	command uint8
	length  uint8
}

// pmbusReads are asked of every power supply at every scrape, in this order.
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
	{pmbusStatusWord, 2},
	{pmbusStatusVout, 1},
	{pmbusStatusIout, 1},
	{pmbusStatusInput, 1},
	{pmbusStatusTemp, 1},
	{pmbusStatusCml, 1},
	{pmbusStatusFans12, 1},
}

// pmbusRatingReads are the most watts a power supply is built for, which the energy totals need. They don't change, so they are asked once and
// then once an hour.
var pmbusRatingReads = []pmbusRead{
	{pmbusMfrPinMax, 2},
	{pmbusMfrPoutMax, 2},
}

// pmbusFactReads are the rest of what a power supply is built to do, asked along with the ratings but only with power_supply_info on.
var pmbusFactReads = []pmbusRead{
	{pmbusCapability, 1},
	{pmbusFanConfig12, 1},
	{pmbusIoutOcWarnLimit, 2},
	{pmbusOtWarnLimit, 2},
	{pmbusRevision, 1},
	{pmbusMfrVinMin, 2},
	{pmbusMfrVinMax, 2},
	{pmbusMfrIoutMax, 2},
	{pmbusMfrTambientMax, 2},
	{pmbusMfrTambientMin, 2},
	{pmbusMfrMaxTemp1, 2},
	{pmbusMfrMaxTemp2, 2},
}

// pmbusInfoReads are text, asked along with the facts. The length here is only the longest a text can be.
var pmbusInfoReads = []pmbusRead{
	{pmbusMfrID, 32},
	{pmbusMfrModel, 32},
	{pmbusMfrRevision, 32},
	{pmbusMfrSerial, 32},
}

// pmbusAsk is one read of one power supply. A text read can be answered at any length.
type pmbusAsk struct {
	supply int
	read   pmbusRead
	text   bool
}

// pmbusAsks is everything to ask a target's power supplies in one scrape: the readings always, and with facts set what the supplies are built
// to do.
func pmbusAsks(target ipmiTarget, facts bool) []pmbusAsk {
	supplies := target.config.PowerSupplies

	var asks []pmbusAsk
	for i := range supplies {
		for _, r := range pmbusReads {
			asks = append(asks, pmbusAsk{supply: i, read: r})
		}
	}
	if !facts {
		return asks
	}

	for i := range supplies {
		for _, r := range pmbusRatingReads {
			asks = append(asks, pmbusAsk{supply: i, read: r})
		}
	}
	if !target.config.PowerSupplyInfo {
		return asks
	}

	for i := range supplies {
		for _, r := range pmbusFactReads {
			asks = append(asks, pmbusAsk{supply: i, read: r})
		}
	}

	// A text starts with its own length, and has to be asked for at exactly that length: asked for more, some supplies ignore the read that
	// follows. So the first time only the length is asked for, and the text itself the time after.
	for i, ps := range supplies {
		known := pmbusFacts.get(pmbusSupplyKey{target.host, ps.Bus, ps.Address})
		for _, r := range pmbusInfoReads {
			length := uint8(1)
			if n, ok := pmbusTextLength(known[r.command]); ok {
				length = n + 1
			}
			asks = append(asks, pmbusAsk{supply: i, read: pmbusRead{r.command, length}, text: true})
		}
	}
	return asks
}

// pmbusTextLength is how long a text says it is, from the first byte of its answer.
func pmbusTextLength(b []byte) (uint8, bool) {
	if len(b) == 0 || b[0] == 0 || b[0] >= 32 {
		return 0, false
	}
	return b[0], true
}

// How long a power supply's facts are kept before they are asked for again, and how soon to ask again when it gave none.
const (
	pmbusFactsMaxAge = time.Hour
	pmbusFactsRetry  = time.Minute
)

// pmbusFacts is the one place power supply facts are kept between scrapes, for every target.
var pmbusFacts = pmbusFactsCache{supplies: map[pmbusSupplyKey]*pmbusSupplyFacts{}}

// pmbusSupplyKey names one power supply.
type pmbusSupplyKey struct {
	host    string
	bus     uint8
	address uint8
}

// pmbusSupplyFacts is what one power supply last said it is built to do, and when it was asked.
type pmbusSupplyFacts struct {
	answers map[uint8][]byte
	asked   time.Time
}

type pmbusFactsCache struct {
	sync.Mutex
	supplies map[pmbusSupplyKey]*pmbusSupplyFacts
}

// due says whether any of a target's power supplies should be asked for its facts again.
func (c *pmbusFactsCache) due(target ipmiTarget) bool {
	c.Lock()
	defer c.Unlock()

	now := pmbusNow()
	for _, ps := range target.config.PowerSupplies {
		facts, ok := c.supplies[pmbusSupplyKey{target.host, ps.Bus, ps.Address}]
		if !ok || now.Sub(facts.asked) > pmbusFactsMaxAge {
			return true
		}

		// Sooner when it gave nothing, or when a text is known only by its length so far.
		waiting := len(facts.answers) == 0
		for _, r := range pmbusInfoReads {
			if _, ok := pmbusTextLength(facts.answers[r.command]); ok && target.config.PowerSupplyInfo && len(facts.answers[r.command]) == 1 {
				waiting = true
			}
		}
		if waiting && now.Sub(facts.asked) > pmbusFactsRetry {
			return true
		}
	}
	return false
}

// store keeps what a power supply answered when asked for its facts. A fact it missed this time keeps its old answer.
func (c *pmbusFactsCache) store(key pmbusSupplyKey, answers map[uint8][]byte) {
	c.Lock()
	defer c.Unlock()

	facts, ok := c.supplies[key]
	if !ok {
		facts = &pmbusSupplyFacts{answers: map[uint8][]byte{}}
		c.supplies[key] = facts
	}

	facts.asked = pmbusNow()
	for _, r := range slices.Concat(pmbusRatingReads, pmbusFactReads) {
		if answer, ok := answers[r.command]; ok {
			facts.answers[r.command] = answer
		}
	}

	// A text that didn't come back at its own length is kept as that length alone, to be asked for properly next time.
	for _, r := range pmbusInfoReads {
		answer, ok := answers[r.command]
		if !ok {
			continue
		}

		if n, ok := pmbusTextLength(answer); ok && len(answer) != int(n)+1 {
			answer = answer[:1]
		}
		facts.answers[r.command] = answer
	}
}

// get is what a power supply last said it is built to do.
func (c *pmbusFactsCache) get(key pmbusSupplyKey) map[uint8][]byte {
	c.Lock()
	defer c.Unlock()

	if facts, ok := c.supplies[key]; ok {
		return maps.Clone(facts.answers)
	}
	return nil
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

	psuRatedInputWattsDesc = prometheus.NewDesc(
		prometheus.BuildFQName(namespace, "psu", "rated_input_watts"),
		"Most power a power supply is built to draw at its input, in watts.",
		[]string{"psu"},
		nil,
	)

	psuRatedOutputWattsDesc = prometheus.NewDesc(
		prometheus.BuildFQName(namespace, "psu", "rated_output_watts"),
		"Most power a power supply is built to deliver at its output, in watts.",
		[]string{"psu"},
		nil,
	)

	psuRatedInputVoltsMinDesc = prometheus.NewDesc(
		prometheus.BuildFQName(namespace, "psu", "rated_input_volts_min"),
		"Lowest input voltage a power supply is built for.",
		[]string{"psu"},
		nil,
	)

	psuRatedInputVoltsMaxDesc = prometheus.NewDesc(
		prometheus.BuildFQName(namespace, "psu", "rated_input_volts_max"),
		"Highest input voltage a power supply is built for.",
		[]string{"psu"},
		nil,
	)

	psuRatedOutputAmperesDesc = prometheus.NewDesc(
		prometheus.BuildFQName(namespace, "psu", "rated_output_amperes"),
		"Most current a power supply is built to deliver on its main output, in amperes.",
		[]string{"psu"},
		nil,
	)

	psuRatedAmbientMinDesc = prometheus.NewDesc(
		prometheus.BuildFQName(namespace, "psu", "rated_ambient_celsius_min"),
		"Coldest surroundings a power supply is built for, in degrees Celsius.",
		[]string{"psu"},
		nil,
	)

	psuRatedAmbientMaxDesc = prometheus.NewDesc(
		prometheus.BuildFQName(namespace, "psu", "rated_ambient_celsius_max"),
		"Warmest surroundings a power supply is built for, in degrees Celsius.",
		[]string{"psu"},
		nil,
	)

	psuRatedTemperatureDesc = prometheus.NewDesc(
		prometheus.BuildFQName(namespace, "psu", "rated_temperature_celsius"),
		"Highest temperature a sensor inside a power supply is built for, in degrees Celsius.",
		[]string{"psu", "sensor"},
		nil,
	)

	psuTemperatureWarningLimitDesc = prometheus.NewDesc(
		prometheus.BuildFQName(namespace, "psu", "temperature_warning_limit_celsius"),
		"Temperature at which a power supply warns that it is too hot, in degrees Celsius.",
		[]string{"psu"},
		nil,
	)

	psuOutputAmperesWarningLimitDesc = prometheus.NewDesc(
		prometheus.BuildFQName(namespace, "psu", "output_amperes_warning_limit"),
		"Output current at which a power supply warns that it is overloaded, in amperes.",
		[]string{"psu"},
		nil,
	)

	psuInfoDesc = prometheus.NewDesc(
		prometheus.BuildFQName(namespace, "psu", "info"),
		"Constant metric with value '1' naming a power supply's maker, model, serial number and revisions.",
		[]string{"psu", "manufacturer", "model", "serial", "revision", "pmbus_version", "capability", "fan_config"},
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

// Input asks every power supply for its readings in one go, and for its facts when they are due.
func (c PMBusCollector) Input(target ipmiTarget) []byte {
	var b strings.Builder
	for _, ask := range pmbusAsks(target, pmbusFacts.due(target)) {
		ps := target.config.PowerSupplies[ask.supply]
		fmt.Fprintf(&b, "0x00 0x06 0x52 0x%02x 0x%02x 0x%02x 0x%02x\n", ps.Bus, ps.Address, ask.read.length, ask.read.command)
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

	// How many answers came back says whether the facts were asked for as well.
	asks, facts := pmbusAsks(target, false), false
	if all := pmbusAsks(target, true); len(responses) == len(all) {
		asks, facts = all, true
	}
	if len(responses) != len(asks) {
		logger.Error("Unexpected number of raw responses", "target", targetName(target.host), "responses", len(responses))
		return 0, fmt.Errorf("unexpected number of raw responses: %d", len(responses))
	}

	answers := make([]map[uint8][]byte, len(supplies))
	for i := range answers {
		answers[i] = map[uint8][]byte{}
	}
	for j, ask := range asks {
		octets := responses[j]
		if len(octets) < 3 || (!ask.text && len(octets) != int(ask.read.length)+2) || octets[1] != "00" {
			logger.Debug("Power supply did not answer", "target", targetName(target.host), "psu", pmbusName(ask.supply, supplies[ask.supply]), "command", ask.read.command, "octets", octets)
			continue
		}

		data := make([]byte, 0, len(octets)-2)
		for _, o := range octets[2:] {
			v, err := strconv.ParseUint(o, 16, 8)
			if err != nil {
				return 0, fmt.Errorf("unexpected octet in raw response: %s", o)
			}
			data = append(data, uint8(v))
		}
		answers[ask.supply][ask.read.command] = data
	}

	return collectPowerSupplies(ch, target, answers, facts)
}

// collectPowerSupplies reports what a target's power supplies answered, one set of answers each. With facts set they were asked for their
// facts too, which are kept for the scrapes that don't ask.
func collectPowerSupplies(ch chan<- prometheus.Metric, target ipmiTarget, answers []map[uint8][]byte, facts bool) (int, error) {
	answered := false
	for i, ps := range target.config.PowerSupplies {
		key := pmbusSupplyKey{target.host, ps.Bus, ps.Address}
		if facts {
			pmbusFacts.store(key, answers[i])
		}

		if collectPowerSupply(ch, target.host, pmbusName(i, ps), ps, answers[i], pmbusFacts.get(key), target.config.PowerSupplyInfo) {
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

// pmbusText is the text in a supply's answer: a length byte, then the text, then padding.
func pmbusText(b []byte) (string, bool) {
	if len(b) == 0 || int(b[0]) >= len(b) {
		return "", false
	}

	text := strings.TrimRight(string(b[1:1+int(b[0])]), " \x00")
	if strings.ContainsFunc(text, func(r rune) bool { return r < 0x20 || r > 0x7e }) {
		return "", false
	}
	return text, true
}

// collectPowerSupply reports what one power supply answered this scrape, and says whether it answered anything. With info set it also reports
// the facts the supply gave earlier, which never change.
func collectPowerSupply(ch chan<- prometheus.Metric, host, name string, ps PowerSupplyConfig, answers, facts map[uint8][]byte, info bool) bool {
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
		rating, _ := pmbusValue(facts[r.rating])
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

	// A supply that has gone quiet keeps none of what it said earlier.
	if !reported || !info {
		return reported
	}

	for _, r := range []struct {
		command uint8
		desc    *prometheus.Desc
		labels  []string
	}{
		{pmbusMfrPinMax, psuRatedInputWattsDesc, nil},
		{pmbusMfrPoutMax, psuRatedOutputWattsDesc, nil},
		{pmbusMfrVinMin, psuRatedInputVoltsMinDesc, nil},
		{pmbusMfrVinMax, psuRatedInputVoltsMaxDesc, nil},
		{pmbusMfrIoutMax, psuRatedOutputAmperesDesc, nil},
		{pmbusMfrTambientMin, psuRatedAmbientMinDesc, nil},
		{pmbusMfrTambientMax, psuRatedAmbientMaxDesc, nil},
		{pmbusMfrMaxTemp1, psuRatedTemperatureDesc, []string{"1"}},
		{pmbusMfrMaxTemp2, psuRatedTemperatureDesc, []string{"2"}},
		{pmbusOtWarnLimit, psuTemperatureWarningLimitDesc, nil},
		{pmbusIoutOcWarnLimit, psuOutputAmperesWarningLimitDesc, nil},
	} {
		if value, ok := pmbusValue(facts[r.command]); ok && pmbusOffered(facts[r.command]) {
			gauge(r.desc, value, r.labels...)
		}
	}

	// Only with maker, model and serial, so the supply is always named the same way. The rest is left blank when the supply doesn't say.
	var labels []string
	for _, command := range []uint8{pmbusMfrID, pmbusMfrModel, pmbusMfrSerial} {
		text, ok := pmbusText(facts[command])
		if !ok {
			break
		}
		labels = append(labels, text)
	}
	if len(labels) == 3 {
		revision, _ := pmbusText(facts[pmbusMfrRevision])
		labels = append(labels, revision)

		// The version is in the top four bits, counted from 1.0.
		version := ""
		if b := facts[pmbusRevision]; len(b) == 1 && b[0] != 0xff {
			version = fmt.Sprintf("1.%d", b[0]>>4)
		}
		labels = append(labels, version)

		for _, command := range []uint8{pmbusCapability, pmbusFanConfig12} {
			text := ""
			if b := facts[command]; len(b) == 1 {
				text = fmt.Sprintf("0x%02x", b[0])
			}
			labels = append(labels, text)
		}
		gauge(psuInfoDesc, 1, labels...)
	}

	return reported
}
