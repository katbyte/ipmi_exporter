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
	"sync"
	"time"

	"github.com/prometheus-community/ipmi_exporter/freeipmi"
)

// selEntry is one entry in a BMC's event log, as log_sel_entries writes it out.
type selEntry struct {
	ID     int64
	Logged string // when the BMC logged it, in UTC, or the BMC's own words when that is not a time
	Sensor string
	Type   string
	State  string
	Event  string
}

// selEntriesSeen holds each BMC's event log as last read, so only what is new since is written out.
var selEntriesSeen = struct {
	sync.Mutex
	byTarget map[string]map[selEntry]bool
}{byTarget: map[string]map[selEntry]bool{}}

// newSELEntries returns the entries that were not in the BMC's log at its last read, and keeps this read for next time.
// The first read of a BMC returns none, so a restart does not write its whole log out again.
func newSELEntries(target string, entries []selEntry) []selEntry {
	read := make(map[selEntry]bool, len(entries))
	for _, e := range entries {
		read[e] = true
	}

	selEntriesSeen.Lock()
	last, seenBefore := selEntriesSeen.byTarget[target]
	selEntriesSeen.byTarget[target] = read
	selEntriesSeen.Unlock()

	if !seenBefore {
		return nil
	}

	var fresh []selEntry
	for _, e := range entries {
		if !last[e] {
			fresh = append(fresh, e)
		}
	}
	return fresh
}

// logSELEntries writes each entry new since the BMC's last read as one line of the exporter's log, for a log shipper to pass on.
func logSELEntries(target ipmiTarget, entries []selEntry) {
	for _, e := range newSELEntries(target.host, entries) {
		logger.Info("Event log entry", "target", targetName(target.host), "id", e.ID, "logged", e.Logged, "sensor", e.Sensor, "type", e.Type, "state", e.State, "event", e.Event)
	}
}

// selEntriesFromFreeIPMI turns ipmi-sel's lines into entries. ipmi-sel prints times in UTC unless told otherwise.
func selEntriesFromFreeIPMI(events []freeipmi.SELEventData) []selEntry {
	entries := make([]selEntry, 0, len(events))
	for _, data := range events {
		logged := data.Date + " " + data.Time
		if t, err := time.Parse(SELDateTimeFormat, logged); err == nil {
			logged = t.UTC().Format(time.RFC3339)
		}

		entries = append(entries, selEntry{ID: data.ID, Logged: logged, Sensor: data.Name, Type: data.Type, State: data.State, Event: data.Event})
	}
	return entries
}
