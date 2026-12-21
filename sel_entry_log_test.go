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
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	ipmitypes "github.com/bougou/go-ipmi/pkg/types"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/prometheus-community/ipmi_exporter/freeipmi"
)

// Made-up entries, one per line as ipmi-sel prints them.
const (
	selLineSupplyLost  = "1,Dec-01-2026,08:15:02,PS1 Status,Power Supply,Critical,Power Supply input lost (AC/DC)"
	selLineSupplyBack  = "2,Dec-01-2026,08:15:40,PS1 Status,Power Supply,Nominal,Presence detected"
	selLineHot         = "3,Dec-02-2026,10:00:00,CPU Temp,Temperature,Critical,Upper Critical - going high ; Sensor Reading = 96.00 C ; Threshold = 95.00 C"
	selLineCool        = "4,Dec-02-2026,10:05:00,CPU Temp,Temperature,Nominal,Upper Critical - going high ; Sensor Reading = 80.00 C ; Threshold = 95.00 C"
	selLineCleared     = "1,Dec-03-2026,12:00:00,SEL,Event Logging Disabled,Nominal,Log Area Reset/Cleared"
	selLineBeforeClock = "2,PostInit,PostInit,Sensor #211,Memory,Warning,Correctable memory error"
)

func TestLogSELEntries(t *testing.T) {
	// A stand-in for ipmi-sel that prints whatever the file "log" holds, and fails while a file named "broken" is there.
	dir := t.TempDir()
	log, broken := filepath.Join(dir, "log"), filepath.Join(dir, "broken")
	script := `#!/bin/sh
[ -e "` + broken + `" ] && { echo "connection timeout" >&2; exit 1; }
cat "` + log + `"
`
	if err := os.WriteFile(filepath.Join(dir, "ipmi-sel"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	var written bytes.Buffer
	oldPath, oldLogger, oldNative := *executablesPath, logger, *nativeIPMI
	t.Cleanup(func() { *executablesPath, logger, *nativeIPMI = oldPath, oldLogger, oldNative })
	*executablesPath, logger, *nativeIPMI = dir, slog.New(slog.NewTextHandler(&written, nil)), false

	selEntriesSeen.Lock()
	clear(selEntriesSeen.byTarget)
	selEntriesSeen.Unlock()

	config := IPMIConfig{Collectors: []CollectorName{SELEventsCollectorName}, LogSELEntries: true}
	c := metaCollector{target: targetLocal, module: "test", config: &SafeConfig{C: &Config{Modules: map[string]IPMIConfig{"test": config}}}}

	up := func(v string) string {
		return "# HELP ipmi_up '1' if a scrape of the IPMI device was successful, '0' otherwise.\n# TYPE ipmi_up gauge\nipmi_up{collector=\"sel-events\"} " + v + "\n"
	}

	for _, step := range []struct {
		about  string
		lines  []string
		broken bool
		up     string
		want   []string // the ids written, in order
	}{
		{"the first read writes nothing, so a restart does not write the whole log again", []string{selLineSupplyLost, selLineSupplyBack}, false, "1", nil},
		{"the same log again writes nothing", []string{selLineSupplyLost, selLineSupplyBack}, false, "1", nil},
		{"an entry added since is written", []string{selLineSupplyLost, selLineSupplyBack, selLineHot}, false, "1", []string{"3"}},
		{"a read that fails writes nothing and forgets nothing", nil, true, "0", nil},
		{"after it, only what is new since the last good read is written", []string{selLineSupplyLost, selLineSupplyBack, selLineHot, selLineCool}, false, "1", []string{"4"}},
		{"a cleared log starts again from one, and that is new too", []string{selLineCleared, selLineBeforeClock}, false, "1", []string{"1", "2"}},
	} {
		if step.broken {
			if err := os.WriteFile(broken, nil, 0o644); err != nil {
				t.Fatal(err)
			}
		} else {
			_ = os.Remove(broken)
			if err := os.WriteFile(log, []byte(strings.Join(step.lines, "\n")+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		written.Reset()

		if err := testutil.CollectAndCompare(c, strings.NewReader(up(step.up)), "ipmi_up"); err != nil {
			t.Errorf("%s: %v", step.about, err)
		}

		var got []string
		for _, line := range strings.Split(written.String(), "\n") {
			if strings.Contains(line, `msg="Event log entry"`) {
				got = append(got, strings.Fields(line[strings.Index(line, " id=")+4:])[0])
			}
		}
		if strings.Join(got, ",") != strings.Join(step.want, ",") {
			t.Errorf("%s: wrote ids %v, want %v\n%s", step.about, got, step.want, written.String())
		}
	}

	// Each line carries what a log shipper needs to file it: which BMC, when the BMC logged it, and what happened.
	selEntriesSeen.Lock()
	selEntriesSeen.byTarget[""] = map[selEntry]bool{}
	selEntriesSeen.Unlock()
	if err := os.WriteFile(log, []byte(selLineHot+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	written.Reset()
	testutil.CollectAndCount(c, "ipmi_up")
	for _, want := range []string{`target=[local]`, `id=3`, `logged=2026-12-02T10:00:00Z`, `sensor="CPU Temp"`, `type=Temperature`, `state=Critical`, `event="Upper Critical - going high ; Sensor Reading = 96.00 C ; Threshold = 95.00 C"`} {
		if !strings.Contains(written.String(), want) {
			t.Errorf("the line lacks %s: %s", want, written.String())
		}
	}

	// Without log_sel_entries nothing is written, however much is new.
	c.config.C.Modules["test"] = IPMIConfig{Collectors: []CollectorName{SELEventsCollectorName}}
	selEntriesSeen.Lock()
	selEntriesSeen.byTarget[""] = map[selEntry]bool{}
	selEntriesSeen.Unlock()
	written.Reset()
	testutil.CollectAndCount(c, "ipmi_up")
	if strings.Contains(written.String(), "Event log entry") {
		t.Errorf("wrote entries with log_sel_entries off: %s", written.String())
	}
}

func TestSELEntriesFromFreeIPMI(t *testing.T) {
	// A time ipmi-sel could not give, such as one logged before the BMC's clock was set, is kept in its own words.
	got := selEntriesFromFreeIPMI([]freeipmi.SELEventData{{ID: 2, Date: "PostInit", Time: "PostInit", Name: "Sensor #211", Type: "Memory", State: "Warning", Event: "Correctable memory error"}})
	if len(got) != 1 || got[0].Logged != "PostInit PostInit" {
		t.Errorf("got %+v, want the time kept as PostInit PostInit", got)
	}
}

func TestSELEntriesFromNative(t *testing.T) {
	logged := time.Date(2026, 12, 2, 10, 0, 0, 0, time.FixedZone("BMC", -7*3600))
	got := selEntriesFromNative([]*ipmitypes.SEL{
		{RecordID: 3, RecordType: ipmitypes.SELRecordType(0x02), Standard: &ipmitypes.SELStandard{Timestamp: logged, SensorType: ipmitypes.SensorTypeTemperature, SensorNumber: 4}},
		{RecordID: 9, RecordType: ipmitypes.SELRecordType(0xe0)},
	})
	if len(got) != 2 {
		t.Fatalf("got %d entries, want 2", len(got))
	}
	if got[0].ID != 3 || got[0].Logged != "2026-12-02T17:00:00Z" || got[0].Type != ipmitypes.SensorTypeTemperature.String() {
		t.Errorf("standard record: got %+v", got[0])
	}
	// A record that is not a standard event keeps its number and kind, and nothing else.
	if got[1].ID != 9 || got[1].Logged != "" || got[1].Type == "" {
		t.Errorf("other record: got %+v", got[1])
	}
}
