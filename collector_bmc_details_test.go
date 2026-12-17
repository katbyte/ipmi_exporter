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
	"context"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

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
)

// bmcDetailTestRecord is a board's own record with made-up names and serials: where each area is, then the board, then the product.
var bmcDetailTestRecord = bytes.Join([][]byte{
	{0x01, 0x00, 0x00, 0x01, 0x06, 0x00, 0x00, 0xf8},
	bmcDetailTestArea(40, []byte{0x01, 0x05, 0x19, 0x00, 0xa0, 0xd5}, "Supermicro", "", "BOARD0000001", ""),
	bmcDetailTestArea(32, []byte{0x01, 0x04, 0x19}, "Acme", "", "", "", "S0001", "rack 4"),
}, nil)

// bmcDetailTestArea is one area of the record: its start, each field as plain text, the end mark, and padding up to its size.
func bmcDetailTestArea(size int, start []byte, fields ...string) []byte {
	area := bytes.Clone(start)
	for _, field := range fields {
		area = append(area, 0xc0|uint8(len(field)))
		area = append(area, field...)
	}
	area = append(area, 0xc1)
	return append(area, make([]byte, size-len(area))...)
}

// bmcDetailTestAnswers are a BMC's answers, shaped like a real one's, by what was asked: where it goes, the command and anything sent with it.
var bmcDetailTestAnswers = func() map[string][]byte {
	answers := map[string][]byte{
		// On, with a main power fault, last switched on by a command, and with a drive fault, a cooling fault and the identify light on.
		"00 01":    {0x29, 0x10, 0x5c},
		"00 0f":    {0x3c, 0x14, 0x07, 0x00, 0x00},
		"0a 40":    {0x51, 0xad, 0x00, 0x7c, 0x1a, 0x00, 0xf1, 0x53, 0x65, 0x00, 0x00, 0x00, 0x00, 0x83},
		"0a 48":    {0x0a, 0xf1, 0x53, 0x65},
		"06 25":    {0x44, 0x01, 0x0a, 0x10, 0x58, 0x02, 0x2c, 0x01},
		"06 3d 00": {0x01, 0x10, 0x03, 0x02, 0x04, 0x81},
		// Three logins: two alike from user 2, with where they came from, and one from a user whose name is not asked for.
		"06 3d 01":          {0x01, 0x10, 0x03, 0x02, 0x04, 0x11, 192, 0, 2, 10, 0x02, 0x00, 0x00, 0x00, 0x00, 0x0a, 0x6f, 0x02},
		"06 3d 02":          {0x02, 0x10, 0x03, 0x02, 0x04, 0x11, 192, 0, 2, 10, 0x02, 0x00, 0x00, 0x00, 0x00, 0x0a, 0x70, 0x02},
		"06 3d 03":          {0x03, 0x10, 0x03, 0x0b, 0x03, 0x11},
		"06 46 02":          append([]byte("admin"), make([]byte, 11)...),
		"00 07":             {0x04, 0x01},
		"06 2f":             {0x09},
		"0c 04 01 00":       {0xff, 0xff, 0x00, 0x00, 0x2a, 0x00, 0x00, 0x00, 0xff, 0xff, 0x00, 0x00, 0x3a, 0x4e, 0x00, 0x00, 0x00, 0x00},
		"06 01":             {0x20, 0x01, 0x01, 0x08, 0x02, 0xbf, 0x7c, 0x2a, 0x00, 0x95, 0x1b},
		"06 04":             {0x55, 0x00},
		"06 37":             {0x00, 0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08, 0x09, 0x0a, 0x0b, 0x0c, 0x0d, 0x0e, 0x0f},
		"0a 5c":             {0x5c, 0xfe},
		"0c 02 01 04 00 00": {0x11, 0x01},
		"0c 02 01 05 00 00": {0x11, 0x02, 0x00, 0x00, 0x00, 0x00, 0x01},
		"0c 02 01 14 00 00": {0x11, 0x2a, 0x80},
		"0c 02 01 1a 00 00": {0x11, 0x01, 0x03, 0x1e, 0x00, 0x1e, 0x00},
	}

	// The record is read a piece at a time. Past its end there is nothing to give.
	for offset := 0; offset < len(bmcDetailTestRecord); offset += bmcDetailFRUChunk {
		piece := bmcDetailTestRecord[offset:min(offset+bmcDetailFRUChunk, len(bmcDetailTestRecord))]
		answers[fmt.Sprintf("0a 11 00 %02x %02x %02x", uint8(offset), uint8(offset>>8), bmcDetailFRUChunk)] = append([]byte{uint8(len(piece))}, piece...)
	}
	return answers
}()

// bmcDetailExpected is what both versions report for it.
const bmcDetailExpected = `
# HELP ipmi_bmc_clock_seconds The BMC's own clock, in seconds since 1970.
# TYPE ipmi_bmc_clock_seconds gauge
ipmi_bmc_clock_seconds 1.70000001e+09
# HELP ipmi_bmc_clock_utc_offset_seconds How far ahead of UTC the BMC says its clock is set, in seconds.
# TYPE ipmi_bmc_clock_utc_offset_seconds gauge
ipmi_bmc_clock_utc_offset_seconds -25200
# HELP ipmi_bmc_event_logging_enabled Whether the BMC is set to write events to the SEL (1=it is, 0=it is not).
# TYPE ipmi_bmc_event_logging_enabled gauge
ipmi_bmc_event_logging_enabled 1
# HELP ipmi_bmc_self_test_fault What the BMC's self test found wrong (1=found, 0=not found).
# TYPE ipmi_bmc_self_test_fault gauge
ipmi_bmc_self_test_fault{fault="boot_block_corrupted"} 0
ipmi_bmc_self_test_fault{fault="fatal_hardware_error"} 0
ipmi_bmc_self_test_fault{fault="firmware_corrupted"} 0
ipmi_bmc_self_test_fault{fault="fru_internal_area_corrupted"} 0
ipmi_bmc_self_test_fault{fault="fru_unreachable"} 0
ipmi_bmc_self_test_fault{fault="ipmb_not_responding"} 0
ipmi_bmc_self_test_fault{fault="sdr_empty"} 0
ipmi_bmc_self_test_fault{fault="sdr_unreachable"} 0
ipmi_bmc_self_test_fault{fault="sel_unreachable"} 0
# HELP ipmi_bmc_self_test_passed Whether the BMC's self test passed (1=passed, 0=failed).
# TYPE ipmi_bmc_self_test_passed gauge
ipmi_bmc_self_test_passed 1
# HELP ipmi_bmc_session_slots Most logins the BMC can have open at once.
# TYPE ipmi_bmc_session_slots gauge
ipmi_bmc_session_slots 16
# HELP ipmi_bmc_sessions Logins the BMC has open over IPMI, by who they are. The exporter's own is among them.
# TYPE ipmi_bmc_sessions gauge
ipmi_bmc_sessions{address="",privilege="operator",user="#11"} 1
ipmi_bmc_sessions{address="192.0.2.10",privilege="administrator",user="admin"} 2
# HELP ipmi_bmc_sessions_active Logins the BMC has open, the exporter's own among them.
# TYPE ipmi_bmc_sessions_active gauge
ipmi_bmc_sessions_active 3
# HELP ipmi_bmc_watchdog_current_countdown_seconds Watchdog initial countdown in seconds
# TYPE ipmi_bmc_watchdog_current_countdown_seconds gauge
ipmi_bmc_watchdog_current_countdown_seconds 30
# HELP ipmi_bmc_watchdog_expired Whether the watchdog has run out while in this use since the flag was last cleared (1=it has, 0=it has not).
# TYPE ipmi_bmc_watchdog_expired gauge
ipmi_bmc_watchdog_expired{name="BIOS FRB2"} 0
ipmi_bmc_watchdog_expired{name="BIOS POST"} 0
ipmi_bmc_watchdog_expired{name="OEM"} 0
ipmi_bmc_watchdog_expired{name="OS LOAD"} 0
ipmi_bmc_watchdog_expired{name="SMS/OS"} 1
# HELP ipmi_bmc_watchdog_initial_countdown_seconds Watchdog initial countdown in seconds
# TYPE ipmi_bmc_watchdog_initial_countdown_seconds gauge
ipmi_bmc_watchdog_initial_countdown_seconds 60
# HELP ipmi_bmc_watchdog_logging_state Watchdog log flag (1: Enabled, 0: Disabled / note: reverse of freeipmi)
# TYPE ipmi_bmc_watchdog_logging_state gauge
ipmi_bmc_watchdog_logging_state 1
# HELP ipmi_bmc_watchdog_pretimeout_interrupt_state Watchdog pre-timeout interrupt (1: active, 0: inactive)
# TYPE ipmi_bmc_watchdog_pretimeout_interrupt_state gauge
ipmi_bmc_watchdog_pretimeout_interrupt_state{interrupt="Messaging Interrupt"} 0
ipmi_bmc_watchdog_pretimeout_interrupt_state{interrupt="NMI / Diagnostic Interrupt"} 0
ipmi_bmc_watchdog_pretimeout_interrupt_state{interrupt="None"} 1
ipmi_bmc_watchdog_pretimeout_interrupt_state{interrupt="SMI"} 0
# HELP ipmi_bmc_watchdog_pretimeout_interval_seconds Watchdog pre-timeout interval in seconds
# TYPE ipmi_bmc_watchdog_pretimeout_interval_seconds gauge
ipmi_bmc_watchdog_pretimeout_interval_seconds 10
# HELP ipmi_bmc_watchdog_timeout_action_state Watchdog timeout action (1: active, 0: inactive)
# TYPE ipmi_bmc_watchdog_timeout_action_state gauge
ipmi_bmc_watchdog_timeout_action_state{action="Hard Reset"} 1
ipmi_bmc_watchdog_timeout_action_state{action="None"} 0
ipmi_bmc_watchdog_timeout_action_state{action="Power Cycle"} 0
ipmi_bmc_watchdog_timeout_action_state{action="Power Down"} 0
# HELP ipmi_bmc_watchdog_timer_state Watchdog timer running (1: running, 0: stopped)
# TYPE ipmi_bmc_watchdog_timer_state gauge
ipmi_bmc_watchdog_timer_state 1
# HELP ipmi_bmc_watchdog_timer_use_state Watchdog timer use (1: active, 0: inactive)
# TYPE ipmi_bmc_watchdog_timer_use_state gauge
ipmi_bmc_watchdog_timer_use_state{name="BIOS FRB2"} 0
ipmi_bmc_watchdog_timer_use_state{name="BIOS POST"} 0
ipmi_bmc_watchdog_timer_use_state{name="OEM"} 0
ipmi_bmc_watchdog_timer_use_state{name="OS LOAD"} 0
ipmi_bmc_watchdog_timer_use_state{name="SMS/OS"} 1
# HELP ipmi_chassis_fault Whether the chassis is raising a fault or another flag (1=raised, 0=clear).
# TYPE ipmi_chassis_fault gauge
ipmi_chassis_fault{fault="cooling_fault"} 1
ipmi_chassis_fault{fault="drive_fault"} 1
ipmi_chassis_fault{fault="front_panel_lockout"} 0
ipmi_chassis_fault{fault="intrusion"} 0
ipmi_chassis_fault{fault="main_power_fault"} 1
ipmi_chassis_fault{fault="power_control_fault"} 0
ipmi_chassis_fault{fault="power_interlock"} 0
ipmi_chassis_fault{fault="power_overload"} 0
# HELP ipmi_chassis_identify_state Whether the chassis identify light is on (1=on, 0=off).
# TYPE ipmi_chassis_identify_state gauge
ipmi_chassis_identify_state 1
# HELP ipmi_chassis_last_power_event What last turned the chassis power off or on (1=this, 0=not this).
# TYPE ipmi_chassis_last_power_event gauge
ipmi_chassis_last_power_event{event="ac_failed"} 0
ipmi_chassis_last_power_event{event="ipmi_command"} 1
ipmi_chassis_last_power_event{event="power_fault"} 0
ipmi_chassis_last_power_event{event="power_interlock"} 0
ipmi_chassis_last_power_event{event="power_overload"} 0
# HELP ipmi_chassis_power_on_hours Hours the chassis has been powered on, as counted by the BMC.
# TYPE ipmi_chassis_power_on_hours gauge
ipmi_chassis_power_on_hours 1812
# HELP ipmi_chassis_power_restore_policy What the chassis does when mains power comes back (1=this, 0=not this).
# TYPE ipmi_chassis_power_restore_policy gauge
ipmi_chassis_power_restore_policy{policy="always_off"} 0
ipmi_chassis_power_restore_policy{policy="always_on"} 0
ipmi_chassis_power_restore_policy{policy="previous"} 1
ipmi_chassis_power_restore_policy{policy="unknown"} 0
# HELP ipmi_chassis_restart_cause What caused the machine's last restart (1=this, 0=not this).
# TYPE ipmi_chassis_restart_cause gauge
ipmi_chassis_restart_cause{cause="chassis_command"} 0
ipmi_chassis_restart_cause{cause="clock_wakeup"} 0
ipmi_chassis_restart_cause{cause="event_filter_power_cycle"} 0
ipmi_chassis_restart_cause{cause="event_filter_reset"} 0
ipmi_chassis_restart_cause{cause="oem"} 0
ipmi_chassis_restart_cause{cause="power_button"} 0
ipmi_chassis_restart_cause{cause="power_restored_always_on"} 0
ipmi_chassis_restart_cause{cause="power_restored_previous"} 0
ipmi_chassis_restart_cause{cause="reset_button"} 0
ipmi_chassis_restart_cause{cause="soft_reset"} 0
ipmi_chassis_restart_cause{cause="unknown"} 0
ipmi_chassis_restart_cause{cause="watchdog"} 1
# HELP ipmi_lan_bad_password_reset_seconds How long before the BMC forgets a user's wrong passwords, in seconds (0=never).
# TYPE ipmi_lan_bad_password_reset_seconds gauge
ipmi_lan_bad_password_reset_seconds 300
# HELP ipmi_lan_bad_password_threshold Wrong passwords in a row before the BMC locks a user out (0=never).
# TYPE ipmi_lan_bad_password_threshold gauge
ipmi_lan_bad_password_threshold 3
# HELP ipmi_lan_info Constant metric with value '1' giving how the BMC's network port is set up.
# TYPE ipmi_lan_info gauge
ipmi_lan_info{address_source="static",mac_address="02:00:00:00:00:01",vlan_id="42"} 1
# HELP ipmi_lan_lockout_seconds How long the BMC keeps a user locked out, in seconds (0=until re-enabled).
# TYPE ipmi_lan_lockout_seconds gauge
ipmi_lan_lockout_seconds 300
# HELP ipmi_lan_packets_total Network packets the BMC has counted on its port. Each count is 16 bits wide and starts over, or stops, at 65535.
# TYPE ipmi_lan_packets_total counter
ipmi_lan_packets_total{kind="ip_address_errors"} 42
ipmi_lan_packets_total{kind="ip_fragments_received"} 0
ipmi_lan_packets_total{kind="ip_header_errors"} 0
ipmi_lan_packets_total{kind="ip_received"} 65535
ipmi_lan_packets_total{kind="ip_sent"} 65535
ipmi_lan_packets_total{kind="rmcp_received"} 20026
ipmi_lan_packets_total{kind="udp_proxy_dropped"} 0
ipmi_lan_packets_total{kind="udp_proxy_received"} 0
ipmi_lan_packets_total{kind="udp_received"} 0
# HELP ipmi_sel_last_addition_timestamp_seconds When the last entry was added to the SEL, by the BMC's own clock, in seconds since 1970.
# TYPE ipmi_sel_last_addition_timestamp_seconds gauge
ipmi_sel_last_addition_timestamp_seconds 1.7e+09
# HELP ipmi_sel_overflow_state Whether the SEL is full and has dropped events (1=dropped, 0=not).
# TYPE ipmi_sel_overflow_state gauge
ipmi_sel_overflow_state 1
# HELP ipmi_system_info Constant metric with value '1' naming the machine: its BMC's ids and what its board's own record says.
# TYPE ipmi_system_info gauge
ipmi_system_info{asset_tag="rack 4",board_date="2022-08-14",board_manufacturer="Supermicro",board_part_number="",board_product="",board_serial="BOARD0000001",chassis_part_number="",chassis_serial="",device_id="32",guid="000102030405060708090a0b0c0d0e0f",product_id="7061",product_manufacturer="Acme",product_name="",product_part_number="",product_serial="S0001",product_version=""} 1
# HELP ipmi_up '1' if a scrape of the IPMI device was successful, '0' otherwise.
# TYPE ipmi_up gauge
ipmi_up{collector="bmc-details"} 1
`

var bmcDetailMetricNames = []string{
	"ipmi_bmc_clock_seconds", "ipmi_bmc_clock_utc_offset_seconds", "ipmi_bmc_self_test_passed", "ipmi_bmc_session_slots", "ipmi_bmc_sessions_active",
	"ipmi_bmc_event_logging_enabled", "ipmi_bmc_self_test_fault", "ipmi_bmc_sessions", "ipmi_bmc_watchdog_expired", "ipmi_chassis_identify_state", "ipmi_chassis_restart_cause",
	"ipmi_bmc_watchdog_timer_state", "ipmi_bmc_watchdog_timer_use_state", "ipmi_bmc_watchdog_logging_state", "ipmi_bmc_watchdog_timeout_action_state",
	"ipmi_bmc_watchdog_pretimeout_interrupt_state", "ipmi_bmc_watchdog_pretimeout_interval_seconds", "ipmi_bmc_watchdog_initial_countdown_seconds",
	"ipmi_bmc_watchdog_current_countdown_seconds", "ipmi_chassis_fault", "ipmi_chassis_last_power_event", "ipmi_chassis_power_on_hours",
	"ipmi_chassis_power_restore_policy", "ipmi_lan_bad_password_reset_seconds", "ipmi_lan_bad_password_threshold", "ipmi_lan_info", "ipmi_lan_lockout_seconds",
	"ipmi_lan_packets_total", "ipmi_sel_last_addition_timestamp_seconds", "ipmi_sel_last_erase_timestamp_seconds", "ipmi_sel_overflow_state", "ipmi_system_info", "ipmi_up",
}

// bmcDetailTestCollector is the exporter's collector for a module running bmc-details, with nothing remembered from another test.
func bmcDetailTestCollector(t *testing.T, target string, config IPMIConfig, native bool) metaCollector {
	t.Helper()

	oldLogger, oldNative := logger, *nativeIPMI
	t.Cleanup(func() { logger, *nativeIPMI = oldLogger, oldNative })
	logger, *nativeIPMI = slog.New(slog.DiscardHandler), native

	bmcDetailFacts.Lock()
	clear(bmcDetailFacts.targets)
	bmcDetailFacts.Unlock()

	config.Collectors = []CollectorName{BMCDetailsCollectorName}
	config.SystemInfo = true
	return metaCollector{target: target, module: "test", config: &SafeConfig{C: &Config{Modules: map[string]IPMIConfig{"test": config}}}}
}

func TestBMCDetailsCollector(t *testing.T) {
	// A stand-in for ipmi-raw. It needs the custom args.
	var cases strings.Builder
	for request, answer := range bmcDetailTestAnswers {
		fmt.Fprintf(&cases, "\t\"0x00 0x%s\") echo \"rcvd: %s 00 % X \" ;;\n", strings.ReplaceAll(request, " ", " 0x"), strings.ToUpper(request[3:5]), answer)
	}
	dir := t.TempDir()
	asked := filepath.Join(dir, "asked")
	script := `#!/bin/sh
[ "$1" = "--custom" ] || exit 1
while read -r line; do
	echo "$line" >> "` + asked + `"
	case "$line" in
` + cases.String() + `	*) echo "rcvd: 11 CB " ;;
	esac
done
`
	if err := os.WriteFile(filepath.Join(dir, "ipmi-raw"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	oldPath := *executablesPath
	t.Cleanup(func() { *executablesPath = oldPath })
	*executablesPath = dir

	c := bmcDetailTestCollector(t, targetLocal, IPMIConfig{CustomArgs: map[CollectorName][]string{BMCDetailsCollectorName: {"--custom"}}}, false)

	// The first scrape asks for the facts as well. The second reports them without asking.
	for _, reads := range []int{len(bmcDetailReads) + len(bmcDetailFactReads) + len(bmcDetailInfoReads), len(bmcDetailReads)} {
		if err := os.RemoveAll(asked); err != nil {
			t.Fatal(err)
		}

		if err := testutil.CollectAndCompare(c, strings.NewReader(bmcDetailExpected), bmcDetailMetricNames...); err != nil {
			t.Error(err)
		}

		lines, err := os.ReadFile(asked)
		if err != nil {
			t.Fatal(err)
		}
		if got := bytes.Count(lines, []byte("\n")); got != reads {
			t.Errorf("asked %d things, want %d", got, reads)
		}
	}

	// Without system_info what never changes is neither asked for nor reported. The rest still is.
	c = bmcDetailTestCollector(t, targetLocal, IPMIConfig{CustomArgs: map[CollectorName][]string{BMCDetailsCollectorName: {"--custom"}}}, false)
	c.config.C.Modules["test"] = func() IPMIConfig { config := c.config.C.Modules["test"]; config.SystemInfo = false; return config }()
	if err := os.RemoveAll(asked); err != nil {
		t.Fatal(err)
	}

	if got := testutil.CollectAndCount(c, "ipmi_system_info", "ipmi_lan_info", "ipmi_lan_lockout_seconds"); got != 0 {
		t.Errorf("got %d metrics that never change, want none", got)
	}
	if got := testutil.CollectAndCount(c, "ipmi_bmc_self_test_passed", "ipmi_chassis_power_on_hours"); got != 2 {
		t.Errorf("got %d of the self test and power-on hours, want 2", got)
	}

	lines, err := os.ReadFile(asked)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := bytes.Count(lines, []byte("\n")), 2*len(bmcDetailReads)+len(bmcDetailFactReads); got != want {
		t.Errorf("asked %d things, want %d", got, want)
	}
}

func TestBMCDetailsNativeCollector(t *testing.T) {
	// A simulated BMC that gives the same answers.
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
	for _, r := range bmcDetailAsks(IPMIConfig{SystemInfo: true}, true) {
		reg.RegisterFunc(ipmitypes.Command{ID: r.command, NetFn: ipmitypes.NetFn(r.netFn)}, func(_ context.Context, _ *handlers.HandlerContext, data []byte) ([]byte, ipmitypes.CompletionCode, error) {
			answer, ok := bmcDetailTestAnswers[strings.TrimSpace(fmt.Sprintf("%02x %02x % x", r.netFn, r.command, data))]
			if !ok {
				return nil, ipmitypes.CompletionCode(0xcb), nil
			}
			return answer, ipmitypes.CodeOK, nil
		})
	}

	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = server.NewServer(b, udp.Wrap(conn), server.WithHandlerRegistry(reg)).Serve(ctx) }()

	c := bmcDetailTestCollector(t, conn.LocalAddr().String(), IPMIConfig{User: "admin", Password: "secret"}, true)
	for range 2 {
		if err := testutil.CollectAndCompare(c, strings.NewReader(bmcDetailExpected), bmcDetailMetricNames...); err != nil {
			t.Error(err)
		}
	}
}

// TestBMCSelfTestFaults: a self test that failed says what it found.
func TestBMCSelfTestFaults(t *testing.T) {
	for _, c := range []struct {
		answer []byte
		want   []string
	}{
		{[]byte{0x57, 0x81}, []string{"firmware_corrupted", "sel_unreachable"}},
		{[]byte{0x58, 0x81}, []string{"fatal_hardware_error"}},
		{[]byte{0x55, 0x00}, nil},
	} {
		bmcDetailTestCollector(t, targetLocal, IPMIConfig{}, false)

		ch := make(chan prometheus.Metric, 64)
		if _, err := collectBMCDetails(ch, ipmiTarget{host: targetLocal}, map[string][]byte{"self test": c.answer}, true); err != nil {
			t.Fatal(err)
		}
		close(ch)

		var got []string
		passed := -1.0
		for m := range ch {
			var metric dto.Metric
			if err := m.Write(&metric); err != nil {
				t.Fatal(err)
			}

			switch {
			case m.Desc() == bmcSelfTestDesc:
				passed = metric.GetGauge().GetValue()
			case m.Desc() == bmcSelfTestFaultDesc && metric.GetGauge().GetValue() == 1:
				got = append(got, metric.GetLabel()[0].GetValue())
			}
		}

		slices.Sort(got)
		if !slices.Equal(got, c.want) || passed != boolToFloat(c.want == nil) {
			t.Errorf("answer % x: got faults %v and passed %v, want %v", c.answer, got, passed, c.want)
		}
	}
}

// TestFRUText: each way a board's record can pack text reads back as text.
func TestFRUText(t *testing.T) {
	for _, c := range []struct {
		kind uint8
		in   []byte
		want string
	}{
		{0, []byte{0x0a, 0xff}, "0aff"},
		{1, []byte{0x12, 0x3b, 0x4c, 0x5a}, "123-4.5"},
		{2, []byte{0x29, 0xdc, 0xa6}, "IPMI"},
		{3, []byte("  Acme\xff "), "Acme"},
	} {
		if got := fruText(c.kind, c.in); got != c.want {
			t.Errorf("kind %d: got %q, want %q", c.kind, got, c.want)
		}
	}

	// A record cut short gives what it can and no more.
	if got := fruFrom(bmcDetailTestRecord[:30]); got != (fruRecord{boardDate: "2022-08-14", boardManufacturer: "Supermicro"}) {
		t.Errorf("got %+v", got)
	}
}
