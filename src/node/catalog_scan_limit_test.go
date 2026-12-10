// Copyright (C) 2026 Homer Server Contributors
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package node

import (
	"strings"
	"testing"

	"github.com/hugr-lab/airport-go/catalog"
)

// TestTableScanAsksForNoMoreThanItReturns: a scan returns one batch of
// scanBatchRows rows. Without a LIMIT in its query the engine built the whole
// table in memory first.
func TestTableScanAsksForNoMoreThanItReturns(t *testing.T) {
	one := &DuckLakeTable{volumeFQNs: []VolumeFQN{{FQN: "lake.main.t"}}}
	two := &DuckLakeTable{volumeFQNs: []VolumeFQN{{FQN: "a.main.t"}, {FQN: "b.main.t"}}}

	for name, c := range map[string]struct {
		opts *catalog.ScanOptions
		want string
	}{
		"no options":       {nil, " LIMIT 10000"},
		"no limit":         {&catalog.ScanOptions{}, " LIMIT 10000"},
		"small limit":      {&catalog.ScanOptions{Limit: 50}, " LIMIT 50"},
		"limit over batch": {&catalog.ScanOptions{Limit: 5000000}, " LIMIT 10000"},
	} {
		for _, table := range []*DuckLakeTable{one, two} {
			if q := table.buildUnionQuery("*", scanRowLimit(c.opts)); !strings.HasSuffix(q, c.want) {
				t.Errorf("%s: query %q does not end with %q", name, q, c.want)
			}
		}
	}
}
