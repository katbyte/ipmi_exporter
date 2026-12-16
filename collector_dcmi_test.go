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
	"context"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bougou/go-ipmi/pkg/bmc"
	"github.com/bougou/go-ipmi/pkg/clock"
	"github.com/bougou/go-ipmi/pkg/hal/mock"
	"github.com/bougou/go-ipmi/pkg/handlers"
	"github.com/bougou/go-ipmi/pkg/server"
	"github.com/bougou/go-ipmi/pkg/transport/udp"
	ipmitypes "github.com/bougou/go-ipmi/pkg/types"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

// dcmiExpected is what both versions report for a BMC drawing 164 watts, with 92 to 311 over the last 985 seconds.
const dcmiExpected = `
# HELP ipmi_dcmi_power_average_watts Average power consumption over the sampling period in Watts.
# TYPE ipmi_dcmi_power_average_watts gauge
ipmi_dcmi_power_average_watts 170
# HELP ipmi_dcmi_power_consumption_watts Current power consumption in Watts.
# TYPE ipmi_dcmi_power_consumption_watts gauge
ipmi_dcmi_power_consumption_watts 164
# HELP ipmi_dcmi_power_maximum_watts Highest power consumption over the sampling period in Watts.
# TYPE ipmi_dcmi_power_maximum_watts gauge
ipmi_dcmi_power_maximum_watts 311
# HELP ipmi_dcmi_power_measurement_state Whether the BMC is measuring power consumption (1=active, 0=not available).
# TYPE ipmi_dcmi_power_measurement_state gauge
ipmi_dcmi_power_measurement_state 1
# HELP ipmi_dcmi_power_minimum_watts Lowest power consumption over the sampling period in Watts.
# TYPE ipmi_dcmi_power_minimum_watts gauge
ipmi_dcmi_power_minimum_watts 92
# HELP ipmi_dcmi_power_sampling_period_seconds Length of the sampling period the lowest, highest and average power consumption cover, in seconds.
# TYPE ipmi_dcmi_power_sampling_period_seconds gauge
ipmi_dcmi_power_sampling_period_seconds 985
# HELP ipmi_dcmi_power_timestamp_seconds When the BMC took the power reading, by its own clock, in seconds since 1970.
# TYPE ipmi_dcmi_power_timestamp_seconds gauge
ipmi_dcmi_power_timestamp_seconds 1.7e+09
# HELP ipmi_up '1' if a scrape of the IPMI device was successful, '0' otherwise.
# TYPE ipmi_up gauge
ipmi_up{collector="dcmi"} 1
`

var dcmiMetricNames = []string{
	"ipmi_dcmi_power_average_watts", "ipmi_dcmi_power_consumption_watts", "ipmi_dcmi_power_maximum_watts", "ipmi_dcmi_power_measurement_state",
	"ipmi_dcmi_power_minimum_watts", "ipmi_dcmi_power_sampling_period_seconds", "ipmi_dcmi_power_timestamp_seconds", "ipmi_up",
}

// dcmiTestCollector is the exporter's collector for a module running dcmi.
func dcmiTestCollector(t *testing.T, target string, config IPMIConfig, native bool) metaCollector {
	t.Helper()

	oldLogger, oldNative := logger, *nativeIPMI
	t.Cleanup(func() { logger, *nativeIPMI = oldLogger, oldNative })
	logger, *nativeIPMI = slog.New(slog.DiscardHandler), native

	config.Collectors = []CollectorName{DCMICollectorName}
	return metaCollector{target: target, module: "test", config: &SafeConfig{C: &Config{Modules: map[string]IPMIConfig{"test": config}}}}
}

func TestDCMICollector(t *testing.T) {
	// A stand-in for ipmi-dcmi.
	dir := t.TempDir()
	script := `#!/bin/sh
[ "$1" = "--get-system-power-statistics" ] || exit 1
echo "Current Power                        : 164 Watts"
echo "Minimum Power over sampling duration : 92 watts"
echo "Maximum Power over sampling duration : 311 watts"
echo "Average Power over sampling duration : 170 watts"
echo "Time Stamp                           : 11/14/2023 - 22:13:20"
echo "Statistics reporting time period     : 985000 milliseconds"
echo "Power Measurement                    : Active"
`
	if err := os.WriteFile(filepath.Join(dir, "ipmi-dcmi"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	oldPath := *executablesPath
	t.Cleanup(func() { *executablesPath = oldPath })
	*executablesPath = dir

	c := dcmiTestCollector(t, targetLocal, IPMIConfig{}, false)
	if err := testutil.CollectAndCompare(c, strings.NewReader(dcmiExpected), dcmiMetricNames...); err != nil {
		t.Error(err)
	}
}

func TestDCMINativeCollector(t *testing.T) {
	// A simulated BMC that answers with the same power reading.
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
	reg.RegisterFunc(ipmitypes.CommandGetDCMIPowerReading, func(context.Context, *handlers.HandlerContext, []byte) ([]byte, ipmitypes.CompletionCode, error) {
		// Current, lowest, highest and average watts, the time, the period in milliseconds, then "measuring".
		return []byte{ipmitypes.GroupExtensionDCMI, 164, 0, 92, 0, 0x37, 0x01, 170, 0, 0x00, 0xf1, 0x53, 0x65, 0xa8, 0x07, 0x0f, 0x00, 0x40}, ipmitypes.CodeOK, nil
	})

	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = server.NewServer(b, udp.Wrap(conn), server.WithHandlerRegistry(reg)).Serve(ctx) }()

	c := dcmiTestCollector(t, conn.LocalAddr().String(), IPMIConfig{User: "admin", Password: "secret"}, true)
	if err := testutil.CollectAndCompare(c, strings.NewReader(dcmiExpected), dcmiMetricNames...); err != nil {
		t.Error(err)
	}
}
