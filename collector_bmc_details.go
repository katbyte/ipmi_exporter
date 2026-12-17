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
	"encoding/hex"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/prometheus-community/ipmi_exporter/freeipmi"
)

const (
	BMCDetailsCollectorName CollectorName = "bmc-details"
)

// bmcDetailRead is one question for the BMC: its name here, which part of the BMC it is for, the command, and anything sent with it.
type bmcDetailRead struct {
	name    string
	netFn   uint8
	command uint8
	data    []byte
}

// bmcDetailLANChannel is the BMC's network port. Nearly every BMC numbers its first one 1, and some refuse to be asked about "this one".
const bmcDetailLANChannel = 0x01

// How much of the board's own record is read, and in what size pieces.
const (
	bmcDetailFRUChunk  = 0x20
	bmcDetailFRUChunks = 8
)

// How many open logins are looked at, and the highest numbered user whose name is asked for. User 1 has no name.
const (
	bmcDetailSessions = 8
	bmcDetailUsers    = 10
)

// bmcDetailReads are asked at every scrape, in this order. The second byte sent with "packets" is zero so the counts are left as they are.
var bmcDetailReads = func() []bmcDetailRead {
	reads := []bmcDetailRead{
		{"chassis", 0x00, 0x01, nil},
		{"power-on hours", 0x00, 0x0f, nil},
		{"event log", 0x0a, 0x40, nil},
		{"clock", 0x0a, 0x48, nil},
		{"watchdog", 0x06, 0x25, nil},
		{"sessions", 0x06, 0x3d, []byte{0x00}},
		{"packets", 0x0c, 0x04, []byte{bmcDetailLANChannel, 0x00}},
	}
	for i := 1; i <= bmcDetailSessions; i++ {
		reads = append(reads, bmcDetailRead{bmcDetailSessionName(i), 0x06, 0x3d, []byte{uint8(i)}})
	}
	return reads
}()

// bmcDetailFactReads are things that change rarely. They are asked once and then once an hour.
var bmcDetailFactReads = func() []bmcDetailRead {
	reads := []bmcDetailRead{
		{"self test", 0x06, 0x04, nil},
		{"clock offset", 0x0a, 0x5c, nil},
		{"restart cause", 0x00, 0x07, nil},
		{"event logging", 0x06, 0x2f, nil},
	}
	for i := 2; i <= bmcDetailUsers; i++ {
		reads = append(reads, bmcDetailRead{bmcDetailUserName(i), 0x06, 0x46, []byte{uint8(i)}})
	}
	return reads
}()

// bmcDetailSessionName is the name of the read of one open login, counted from 1.
func bmcDetailSessionName(i int) string {
	return "session " + strconv.Itoa(i)
}

// bmcDetailUserName is the name of the read of one user's name.
func bmcDetailUserName(id int) string {
	return "user " + strconv.Itoa(id)
}

// bmcDetailInfoReads are what names the machine and how its network port is set up, asked along with the facts but only with system_info on.
var bmcDetailInfoReads = func() []bmcDetailRead {
	reads := []bmcDetailRead{
		{"device", 0x06, 0x01, nil},
		{"guid", 0x06, 0x37, nil},
		{"address source", 0x0c, 0x02, []byte{bmcDetailLANChannel, 4, 0x00, 0x00}},
		{"mac address", 0x0c, 0x02, []byte{bmcDetailLANChannel, 5, 0x00, 0x00}},
		{"vlan", 0x0c, 0x02, []byte{bmcDetailLANChannel, 20, 0x00, 0x00}},
		{"bad passwords", 0x0c, 0x02, []byte{bmcDetailLANChannel, 26, 0x00, 0x00}},
	}
	for i := range bmcDetailFRUChunks {
		offset := i * bmcDetailFRUChunk
		reads = append(reads, bmcDetailRead{bmcDetailFRUName(i), 0x0a, 0x11, []byte{0x00, uint8(offset), uint8(offset >> 8), bmcDetailFRUChunk}})
	}
	return reads
}()

// bmcDetailFRUName is the name of one piece of the board's own record.
func bmcDetailFRUName(i int) string {
	return "fru " + strconv.Itoa(i)
}

// bmcDetailAsks is everything to ask the BMC in one scrape: the readings always, and with facts set the things that change rarely.
func bmcDetailAsks(config IPMIConfig, facts bool) []bmcDetailRead {
	if !facts {
		return bmcDetailReads
	}
	if !config.SystemInfo {
		return slices.Concat(bmcDetailReads, bmcDetailFactReads)
	}
	return slices.Concat(bmcDetailReads, bmcDetailFactReads, bmcDetailInfoReads)
}

// How long a BMC's facts are kept before they are asked for again, and how soon to ask again when it gave none.
const (
	bmcDetailFactsMaxAge = time.Hour
	bmcDetailFactsRetry  = time.Minute
)

// bmcDetailNow is the clock the facts are timed with. A variable so tests can set it.
var bmcDetailNow = time.Now

// bmcDetailFacts is the one place BMC facts are kept between scrapes, for every target.
var bmcDetailFacts = bmcDetailFactsCache{targets: map[string]*bmcDetailTargetFacts{}}

// bmcDetailTargetFacts is what one BMC last answered when asked for its facts, and when it was asked.
type bmcDetailTargetFacts struct {
	answers map[string][]byte
	asked   time.Time
}

type bmcDetailFactsCache struct {
	sync.Mutex
	targets map[string]*bmcDetailTargetFacts
}

// due says whether a BMC should be asked for its facts again.
func (c *bmcDetailFactsCache) due(host string) bool {
	c.Lock()
	defer c.Unlock()

	facts, ok := c.targets[host]
	if !ok {
		return true
	}

	age := bmcDetailNow().Sub(facts.asked)
	return age > bmcDetailFactsMaxAge || (len(facts.answers) == 0 && age > bmcDetailFactsRetry)
}

// store keeps what a BMC answered when asked for its facts. A fact it missed this time keeps its old answer.
func (c *bmcDetailFactsCache) store(host string, answers map[string][]byte) {
	c.Lock()
	defer c.Unlock()

	facts, ok := c.targets[host]
	if !ok {
		facts = &bmcDetailTargetFacts{answers: map[string][]byte{}}
		c.targets[host] = facts
	}

	facts.asked = bmcDetailNow()
	for _, r := range slices.Concat(bmcDetailFactReads, bmcDetailInfoReads) {
		if answer, ok := answers[r.name]; ok {
			facts.answers[r.name] = answer
		}
	}
}

// get is what a BMC last answered when asked for its facts.
func (c *bmcDetailFactsCache) get(host string) map[string][]byte {
	c.Lock()
	defer c.Unlock()

	if facts, ok := c.targets[host]; ok {
		return maps.Clone(facts.answers)
	}
	return nil
}

var (
	chassisFaultDesc = prometheus.NewDesc(
		prometheus.BuildFQName(namespace, "chassis", "fault"),
		"Whether the chassis is raising a fault or another flag (1=raised, 0=clear).",
		[]string{"fault"},
		nil,
	)

	chassisLastPowerEventDesc = prometheus.NewDesc(
		prometheus.BuildFQName(namespace, "chassis", "last_power_event"),
		"What last turned the chassis power off or on (1=this, 0=not this).",
		[]string{"event"},
		nil,
	)

	chassisPowerRestorePolicyDesc = prometheus.NewDesc(
		prometheus.BuildFQName(namespace, "chassis", "power_restore_policy"),
		"What the chassis does when mains power comes back (1=this, 0=not this).",
		[]string{"policy"},
		nil,
	)

	chassisIdentifyDesc = prometheus.NewDesc(
		prometheus.BuildFQName(namespace, "chassis", "identify_state"),
		"Whether the chassis identify light is on (1=on, 0=off).",
		[]string{},
		nil,
	)

	chassisRestartCauseDesc = prometheus.NewDesc(
		prometheus.BuildFQName(namespace, "chassis", "restart_cause"),
		"What caused the machine's last restart (1=this, 0=not this).",
		[]string{"cause"},
		nil,
	)

	bmcWatchdogExpiredDesc = prometheus.NewDesc(
		prometheus.BuildFQName(namespace, "bmc_watchdog", "expired"),
		"Whether the watchdog has run out while in this use since the flag was last cleared (1=it has, 0=it has not).",
		[]string{"name"},
		nil,
	)

	bmcSelfTestFaultDesc = prometheus.NewDesc(
		prometheus.BuildFQName(namespace, "bmc", "self_test_fault"),
		"What the BMC's self test found wrong (1=found, 0=not found).",
		[]string{"fault"},
		nil,
	)

	bmcEventLoggingDesc = prometheus.NewDesc(
		prometheus.BuildFQName(namespace, "bmc", "event_logging_enabled"),
		"Whether the BMC is set to write events to the SEL (1=it is, 0=it is not).",
		[]string{},
		nil,
	)

	bmcSessionsDesc = prometheus.NewDesc(
		prometheus.BuildFQName(namespace, "bmc", "sessions"),
		"Logins the BMC has open over IPMI, by who they are. The exporter's own is among them.",
		[]string{"user", "privilege", "address"},
		nil,
	)

	chassisPowerOnHoursDesc = prometheus.NewDesc(
		prometheus.BuildFQName(namespace, "chassis", "power_on_hours"),
		"Hours the chassis has been powered on, as counted by the BMC.",
		[]string{},
		nil,
	)

	selOverflowDesc = prometheus.NewDesc(
		prometheus.BuildFQName(namespace, "sel", "overflow_state"),
		"Whether the SEL is full and has dropped events (1=dropped, 0=not).",
		[]string{},
		nil,
	)

	selLastAdditionDesc = prometheus.NewDesc(
		prometheus.BuildFQName(namespace, "sel", "last_addition_timestamp_seconds"),
		"When the last entry was added to the SEL, by the BMC's own clock, in seconds since 1970.",
		[]string{},
		nil,
	)

	selLastEraseDesc = prometheus.NewDesc(
		prometheus.BuildFQName(namespace, "sel", "last_erase_timestamp_seconds"),
		"When the SEL was last erased, by the BMC's own clock, in seconds since 1970.",
		[]string{},
		nil,
	)

	bmcClockDesc = prometheus.NewDesc(
		prometheus.BuildFQName(namespace, "bmc", "clock_seconds"),
		"The BMC's own clock, in seconds since 1970.",
		[]string{},
		nil,
	)

	bmcClockOffsetDesc = prometheus.NewDesc(
		prometheus.BuildFQName(namespace, "bmc", "clock_utc_offset_seconds"),
		"How far ahead of UTC the BMC says its clock is set, in seconds.",
		[]string{},
		nil,
	)

	bmcSelfTestDesc = prometheus.NewDesc(
		prometheus.BuildFQName(namespace, "bmc", "self_test_passed"),
		"Whether the BMC's self test passed (1=passed, 0=failed).",
		[]string{},
		nil,
	)

	bmcSessionsActiveDesc = prometheus.NewDesc(
		prometheus.BuildFQName(namespace, "bmc", "sessions_active"),
		"Logins the BMC has open, the exporter's own among them.",
		[]string{},
		nil,
	)

	bmcSessionSlotsDesc = prometheus.NewDesc(
		prometheus.BuildFQName(namespace, "bmc", "session_slots"),
		"Most logins the BMC can have open at once.",
		[]string{},
		nil,
	)

	lanPacketsDesc = prometheus.NewDesc(
		prometheus.BuildFQName(namespace, "lan", "packets_total"),
		"Network packets the BMC has counted on its port. Each count is 16 bits wide and starts over, or stops, at 65535.",
		[]string{"kind"},
		nil,
	)

	lanInfoDesc = prometheus.NewDesc(
		prometheus.BuildFQName(namespace, "lan", "info"),
		"Constant metric with value '1' giving how the BMC's network port is set up.",
		[]string{"address_source", "mac_address", "vlan_id"},
		nil,
	)

	lanBadPasswordThresholdDesc = prometheus.NewDesc(
		prometheus.BuildFQName(namespace, "lan", "bad_password_threshold"),
		"Wrong passwords in a row before the BMC locks a user out (0=never).",
		[]string{},
		nil,
	)

	lanBadPasswordResetDesc = prometheus.NewDesc(
		prometheus.BuildFQName(namespace, "lan", "bad_password_reset_seconds"),
		"How long before the BMC forgets a user's wrong passwords, in seconds (0=never).",
		[]string{},
		nil,
	)

	lanLockoutDesc = prometheus.NewDesc(
		prometheus.BuildFQName(namespace, "lan", "lockout_seconds"),
		"How long the BMC keeps a user locked out, in seconds (0=until re-enabled).",
		[]string{},
		nil,
	)

	systemInfoDesc = prometheus.NewDesc(
		prometheus.BuildFQName(namespace, "system", "info"),
		"Constant metric with value '1' naming the machine: its BMC's ids and what its board's own record says.",
		[]string{"device_id", "product_id", "guid", "board_date", "board_manufacturer", "board_product", "board_serial", "board_part_number", "product_manufacturer", "product_name", "product_part_number", "product_version", "product_serial", "asset_tag", "chassis_part_number", "chassis_serial"},
		nil,
	)
)

// What each bit means, from the lowest bit up. A bit with no name is not reported.
var (
	bmcDetailPowerFaults     = []string{"", "power_overload", "power_interlock", "main_power_fault", "power_control_fault"}
	bmcDetailChassisFaults   = []string{"intrusion", "front_panel_lockout", "drive_fault", "cooling_fault"}
	bmcDetailPowerEvents     = []string{"ac_failed", "power_overload", "power_interlock", "power_fault", "ipmi_command"}
	bmcDetailRestorePolicies = []string{"always_off", "previous", "always_on", "unknown"}
	bmcDetailAddressSources  = []string{"unspecified", "static", "dhcp", "bios", "other"}
	bmcDetailRestartCauses   = []string{"unknown", "chassis_command", "reset_button", "power_button", "watchdog", "oem", "power_restored_always_on", "power_restored_previous", "event_filter_reset", "event_filter_power_cycle", "soft_reset", "clock_wakeup"}
	bmcDetailSelfTestFaults  = []string{"firmware_corrupted", "boot_block_corrupted", "fru_internal_area_corrupted", "sdr_empty", "ipmb_not_responding", "fru_unreachable", "sdr_unreachable", "sel_unreachable"}
	bmcDetailPrivileges      = []string{"", "callback", "user", "operator", "administrator", "oem"}
	bmcDetailPacketKinds     = []string{"ip_received", "ip_header_errors", "ip_address_errors", "ip_fragments_received", "ip_sent", "udp_received", "rmcp_received", "udp_proxy_received", "udp_proxy_dropped"}
)

type BMCDetailsCollector struct{}

func (c BMCDetailsCollector) Name() CollectorName {
	return BMCDetailsCollectorName
}

func (c BMCDetailsCollector) Cmd() string {
	return "ipmi-raw"
}

func (c BMCDetailsCollector) Args() []string {
	// ipmi-raw takes its requests from Input instead.
	return []string{}
}

// Input asks the BMC for everything in one go, and for its facts when they are due.
func (c BMCDetailsCollector) Input(target ipmiTarget) []byte {
	var b strings.Builder
	for _, r := range bmcDetailAsks(target.config, bmcDetailFacts.due(target.host)) {
		fmt.Fprintf(&b, "0x00 0x%02x 0x%02x", r.netFn, r.command)
		for _, v := range r.data {
			fmt.Fprintf(&b, " 0x%02x", v)
		}
		b.WriteString("\n")
	}
	return []byte(b.String())
}

func (c BMCDetailsCollector) Collect(result freeipmi.Result, ch chan<- prometheus.Metric, target ipmiTarget) (int, error) {
	responses, err := freeipmi.GetRawResponses(result)
	if err != nil {
		logger.Error("Failed to collect BMC details", "target", targetName(target.host), "error", err)
		return 0, err
	}

	// How many answers came back says whether the facts were asked for as well.
	asks, facts := bmcDetailAsks(target.config, false), false
	if all := bmcDetailAsks(target.config, true); len(responses) == len(all) {
		asks, facts = all, true
	}
	if len(responses) != len(asks) {
		logger.Error("Unexpected number of raw responses", "target", targetName(target.host), "responses", len(responses))
		return 0, fmt.Errorf("unexpected number of raw responses: %d", len(responses))
	}

	answers := map[string][]byte{}
	for i, r := range asks {
		// The command, then whether it worked, then the answer.
		octets := responses[i]
		if len(octets) < 2 || octets[1] != "00" {
			logger.Debug("BMC did not answer", "target", targetName(target.host), "read", r.name, "octets", octets)
			continue
		}

		data, err := hex.DecodeString(strings.Join(octets[2:], ""))
		if err != nil {
			return 0, fmt.Errorf("unexpected octets in raw response: %v", octets)
		}
		answers[r.name] = data
	}

	return collectBMCDetails(ch, target, answers, facts)
}

// collectBMCDetails reports what a BMC answered. With facts set it was asked for its facts too, which are kept for the scrapes that don't ask.
func collectBMCDetails(ch chan<- prometheus.Metric, target ipmiTarget, answers map[string][]byte, facts bool) (int, error) {
	if len(answers) == 0 {
		logger.Error("BMC answered nothing", "target", targetName(target.host))
		return 0, fmt.Errorf("BMC answered nothing")
	}

	if facts {
		bmcDetailFacts.store(target.host, answers)
	}
	known := bmcDetailFacts.get(target.host)

	gauge := func(desc *prometheus.Desc, value float64, labels ...string) {
		ch <- prometheus.MustNewConstMetric(desc, prometheus.GaugeValue, value, labels...)
	}
	flags := func(desc *prometheus.Desc, bits uint8, names []string) {
		for i, name := range names {
			if name != "" {
				gauge(desc, float64(bits>>i&1), name)
			}
		}
	}
	choice := func(desc *prometheus.Desc, chosen int, names []string) {
		for i, name := range names {
			gauge(desc, boolToFloat(i == chosen), name)
		}
	}

	// Power state, then what last switched the power, then the rest.
	if b := answers["chassis"]; len(b) >= 3 {
		flags(chassisFaultDesc, b[0], bmcDetailPowerFaults)
		flags(chassisFaultDesc, b[2], bmcDetailChassisFaults)
		flags(chassisLastPowerEventDesc, b[1], bmcDetailPowerEvents)
		choice(chassisPowerRestorePolicyDesc, int(b[0]>>5&3), bmcDetailRestorePolicies)

		// Only on a chassis that says it can report its identify light. Either kind of on counts as on.
		if b[2]&0x40 != 0 {
			gauge(chassisIdentifyDesc, boolToFloat(b[2]>>4&3 != 0))
		}
	}

	// How many minutes one count is worth, then the count.
	if b := answers["power-on hours"]; len(b) >= 5 {
		gauge(chassisPowerOnHoursDesc, float64(bmcDetailUint(b[1:5]))*float64(b[0])/60)
	}

	// A time of zero or all ones is one the BMC doesn't have.
	if b := answers["event log"]; len(b) >= 14 {
		gauge(selOverflowDesc, float64(b[13]>>7))
		if added := bmcDetailUint(b[5:9]); added != 0 && added != 0xffffffff {
			gauge(selLastAdditionDesc, float64(added))
		}
		if erased := bmcDetailUint(b[9:13]); erased != 0 && erased != 0xffffffff {
			gauge(selLastEraseDesc, float64(erased))
		}
	}

	if b := answers["clock"]; len(b) >= 4 {
		gauge(bmcClockDesc, float64(bmcDetailUint(b[:4])))
	}

	// Minutes, below zero for behind UTC. 0x07ff is a BMC that doesn't know.
	if b := known["clock offset"]; len(b) >= 2 && bmcDetailUint(b[:2]) != 0x07ff {
		gauge(bmcClockOffsetDesc, float64(int16(bmcDetailUint(b[:2])))*60)
	}

	// The bmc-watchdog collector reports the same thing, so not when it is on too.
	if b := answers["watchdog"]; len(b) >= 8 && !slices.Contains(target.config.Collectors, BMCWatchdogCollectorName) {
		gauge(bmcWatchdogTimerDesc, float64(b[0]>>6&1))
		choice(bmcWatchdogTimerUseDesc, int(b[0]&7)-1, watchdogTimerUses)
		gauge(bmcWatchdogLoggingDesc, boolToFloat(b[0]>>7 == 0))
		choice(bmcWatchdogTimeoutActionDesc, int(b[1]&7), watchdogTimeoutActions)
		choice(bmcWatchdogPretimeoutInterruptDesc, int(b[1]>>4&7), watchdogPretimeoutInterrupts)
		gauge(bmcWatchdogPretimeoutIntervalDesc, float64(b[2]))
		gauge(bmcWatchdogInitialCountdownDesc, float64(bmcDetailUint(b[4:6]))/10)
		gauge(bmcWatchdogCurrentCountdownDesc, float64(bmcDetailUint(b[6:8]))/10)
	}

	// One flag for each use, starting at the second bit.
	if b := answers["watchdog"]; len(b) >= 8 {
		flags(bmcWatchdogExpiredDesc, b[3]>>1, watchdogTimerUses)
	}

	if b := answers["sessions"]; len(b) >= 3 {
		gauge(bmcSessionSlotsDesc, float64(b[1]&0x3f))
		gauge(bmcSessionsActiveDesc, float64(b[2]&0x3f))
	}
	collectSessions(ch, answers, known)

	if b := answers["packets"]; len(b) >= 2*len(bmcDetailPacketKinds) {
		for i, kind := range bmcDetailPacketKinds {
			ch <- prometheus.MustNewConstMetric(lanPacketsDesc, prometheus.CounterValue, float64(bmcDetailUint(b[2*i:2*i+2])), kind)
		}
	}

	// 0x55 is a pass, 0x56 a BMC that has no self test, 0x57 a list of what is wrong, and 0x58 a failure too bad to say more.
	if b := known["self test"]; len(b) >= 2 && b[0] != 0x56 {
		gauge(bmcSelfTestDesc, boolToFloat(b[0] == 0x55))

		var found uint8
		if b[0] == 0x57 {
			found = b[1]
		}
		flags(bmcSelfTestFaultDesc, found, bmcDetailSelfTestFaults)
		gauge(bmcSelfTestFaultDesc, boolToFloat(b[0] == 0x58), "fatal_hardware_error")
	}

	if b := known["restart cause"]; len(b) >= 1 {
		choice(chassisRestartCauseDesc, int(b[0]&0x0f), bmcDetailRestartCauses)
	}

	if b := known["event logging"]; len(b) >= 1 {
		gauge(bmcEventLoggingDesc, float64(b[0]>>3&1))
	}

	if target.config.SystemInfo {
		collectLANInfo(ch, known)
		collectSystemInfo(ch, known)
	}

	return 1, nil
}

// collectSessions reports who has a login open: the user, how much they may do and, where the BMC gives it, the address they came from.
// Logins that look the same are counted together.
func collectSessions(ch chan<- prometheus.Metric, answers, known map[string][]byte) {
	type session struct{ user, privilege, address string }

	counts := map[session]int{}
	for i := 1; i <= bmcDetailSessions; i++ {
		// Its handle, two counts, the user's number, the privilege, the channel, and then for some BMCs the address. No handle is no login.
		b := answers[bmcDetailSessionName(i)]
		if len(b) < 5 || b[0] == 0 {
			continue
		}

		// A name is padded with zeroes. A user whose name isn't known is given by number.
		id := int(b[3] & 0x3f)
		s := session{user: strings.TrimRight(string(known[bmcDetailUserName(id)]), "\x00")}
		if s.user == "" {
			s.user = "#" + strconv.Itoa(id)
		}
		if privilege := int(b[4] & 0x0f); privilege < len(bmcDetailPrivileges) {
			s.privilege = bmcDetailPrivileges[privilege]
		}
		if len(b) >= 10 {
			s.address = fmt.Sprintf("%d.%d.%d.%d", b[6], b[7], b[8], b[9])
		}
		counts[s]++
	}

	for s, count := range counts {
		ch <- prometheus.MustNewConstMetric(bmcSessionsDesc, prometheus.GaugeValue, float64(count), s.user, s.privilege, s.address)
	}
}

// bmcDetailUint is a number from its bytes, lowest first.
func bmcDetailUint(b []byte) uint32 {
	var v uint32
	for i, octet := range b {
		v |= uint32(octet) << (8 * i)
	}
	return v
}

// collectLANInfo reports how the BMC's network port is set up. Each answer starts with a byte that is skipped.
func collectLANInfo(ch chan<- prometheus.Metric, known map[string][]byte) {
	source, mac, vlan := "", "", ""
	if b := known["address source"]; len(b) >= 2 && int(b[1]&0x0f) < len(bmcDetailAddressSources) {
		source = bmcDetailAddressSources[b[1]&0x0f]
	}
	if b := known["mac address"]; len(b) >= 7 {
		mac = fmt.Sprintf("%02x:%02x:%02x:%02x:%02x:%02x", b[1], b[2], b[3], b[4], b[5], b[6])
	}

	// The top bit says whether a VLAN is in use at all.
	if b := known["vlan"]; len(b) >= 3 && b[2]&0x80 != 0 {
		vlan = strconv.Itoa(int(bmcDetailUint(b[1:3]) & 0x0fff))
	}
	if source != "" || mac != "" {
		ch <- prometheus.MustNewConstMetric(lanInfoDesc, prometheus.GaugeValue, 1, source, mac, vlan)
	}

	// The count, then two lengths of time in tens of seconds.
	if b := known["bad passwords"]; len(b) >= 7 {
		ch <- prometheus.MustNewConstMetric(lanBadPasswordThresholdDesc, prometheus.GaugeValue, float64(b[2]))
		ch <- prometheus.MustNewConstMetric(lanBadPasswordResetDesc, prometheus.GaugeValue, float64(bmcDetailUint(b[3:5]))*10)
		ch <- prometheus.MustNewConstMetric(lanLockoutDesc, prometheus.GaugeValue, float64(bmcDetailUint(b[5:7]))*10)
	}
}

// collectSystemInfo reports what names the machine: the BMC's ids and its board's own record.
func collectSystemInfo(ch chan<- prometheus.Metric, known map[string][]byte) {
	device, product, guid := "", "", ""
	if b := known["device"]; len(b) >= 11 {
		device, product = strconv.Itoa(int(b[0])), strconv.Itoa(int(bmcDetailUint(b[9:11])))
	}
	if b := known["guid"]; len(b) == 16 {
		guid = hex.EncodeToString(b)
	}

	// Each piece starts with how many bytes it holds. The record stops at the first piece that is missing or short.
	var record []byte
	for i := range bmcDetailFRUChunks {
		b := known[bmcDetailFRUName(i)]
		if len(b) < 1 || int(b[0]) != len(b)-1 {
			break
		}

		record = append(record, b[1:]...)
		if b[0] != bmcDetailFRUChunk {
			break
		}
	}
	fru := fruFrom(record)

	if device == "" && guid == "" && fru == (fruRecord{}) {
		return
	}
	ch <- prometheus.MustNewConstMetric(systemInfoDesc, prometheus.GaugeValue, 1, device, product, guid, fru.boardDate, fru.boardManufacturer, fru.boardProduct, fru.boardSerial, fru.boardPartNumber, fru.productManufacturer, fru.productName, fru.productPartNumber, fru.productVersion, fru.productSerial, fru.assetTag, fru.chassisPartNumber, fru.chassisSerial)
}

// fruRecord is what a board's own record says about the machine. Anything it leaves out is blank.
type fruRecord struct {
	boardDate           string
	boardManufacturer   string
	boardProduct        string
	boardSerial         string
	boardPartNumber     string
	productManufacturer string
	productName         string
	productPartNumber   string
	productVersion      string
	productSerial       string
	assetTag            string
	chassisPartNumber   string
	chassisSerial       string
}

// fruEpoch is where a board's manufacture date counts its minutes from.
var fruEpoch = time.Date(1996, 1, 1, 0, 0, 0, 0, time.UTC)

// fruFrom reads a board's own record, or as much of it as was read. It starts with where each area is, counted in eights of bytes.
func fruFrom(record []byte) fruRecord {
	var fru fruRecord
	if len(record) < 8 || record[0]&0x0f != 1 {
		return fru
	}

	// An area starts with its version and its length. Zero is an area that isn't there.
	area := func(at uint8, skip int) []byte {
		start := int(at) * 8
		if start == 0 || start+2 > len(record) {
			return nil
		}

		end := min(start+int(record[start+1])*8, len(record))
		if start+skip > end {
			return nil
		}
		return record[start+skip : end]
	}

	if b := area(record[2], 3); b != nil {
		fruFields(b, &fru.chassisPartNumber, &fru.chassisSerial)
	}

	// The date is minutes since the start of 1996, and zero when it isn't given.
	if b := area(record[3], 6); b != nil {
		if minutes := bmcDetailUint(record[int(record[3])*8+3 : int(record[3])*8+6]); minutes != 0 {
			fru.boardDate = fruEpoch.Add(time.Duration(minutes) * time.Minute).Format("2006-01-02")
		}
		fruFields(b, &fru.boardManufacturer, &fru.boardProduct, &fru.boardSerial, &fru.boardPartNumber)
	}

	if b := area(record[4], 3); b != nil {
		fruFields(b, &fru.productManufacturer, &fru.productName, &fru.productPartNumber, &fru.productVersion, &fru.productSerial, &fru.assetTag)
	}

	return fru
}

// fruFields reads an area's fields into the given places, in order. Each field starts with a byte giving its kind and length; 0xc1 ends them.
func fruFields(b []byte, into ...*string) {
	for _, field := range into {
		if len(b) == 0 || b[0] == 0xc1 {
			return
		}

		kind, length := b[0]>>6, int(b[0]&0x3f)
		if 1+length > len(b) {
			return
		}
		*field = fruText(kind, b[1:1+length])
		b = b[1+length:]
	}
}

// fruText is one field as text: plain bytes as hex, digits packed two to a byte, letters packed four to three bytes, or text as it is.
func fruText(kind uint8, b []byte) string {
	var text string
	switch kind {
	case 0:
		text = hex.EncodeToString(b)
	case 1:
		const digits = "0123456789 -.???"
		for _, v := range b {
			text += string(digits[v>>4]) + string(digits[v&0x0f])
		}
	case 2:
		for i := 0; i+3 <= len(b); i += 3 {
			packed := uint32(b[i]) | uint32(b[i+1])<<8 | uint32(b[i+2])<<16
			for range 4 {
				text += string(rune(0x20 + packed&0x3f))
				packed >>= 6
			}
		}
	default:
		text = strings.Map(func(r rune) rune {
			if r < 0x20 || r > 0x7e {
				return -1
			}
			return r
		}, string(b))
	}
	return strings.TrimSpace(text)
}
