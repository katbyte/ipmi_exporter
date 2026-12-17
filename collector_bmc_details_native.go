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

	ipmitypes "github.com/bougou/go-ipmi/pkg/types"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/prometheus-community/ipmi_exporter/freeipmi"
)

type BMCDetailsNativeCollector struct{}

func (c BMCDetailsNativeCollector) Name() CollectorName {
	// The name is intentionally the same as the non-native collector
	return BMCDetailsCollectorName
}

func (c BMCDetailsNativeCollector) Cmd() string {
	return ""
}

func (c BMCDetailsNativeCollector) Args() []string {
	return []string{}
}

func (c BMCDetailsNativeCollector) Collect(_ freeipmi.Result, ch chan<- prometheus.Metric, target ipmiTarget) (int, error) {
	ctx := context.TODO()
	client, err := NewNativeClient(ctx, target)
	if err != nil {
		return 0, err
	}
	defer CloseNativeClient(ctx, client)

	facts := bmcDetailFacts.due(target.host)
	answers := map[string][]byte{}
	for _, r := range bmcDetailAsks(target.config, facts) {
		res, err := client.RawCommand(ctx, ipmitypes.NetFn(r.netFn), r.command, r.data, r.name)
		if err != nil {
			logger.Debug("BMC did not answer", "target", targetName(target.host), "read", r.name, "error", err)
			continue
		}
		answers[r.name] = res.Response
	}

	return collectBMCDetails(ch, target, answers, facts)
}
