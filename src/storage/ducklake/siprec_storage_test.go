// Copyright (C) 2026 Homer Server Contributors
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package ducklake

import (
	"database/sql"
	"testing"
	"time"
)

// TestWriteSiprecRowAppendsThroughRealAppender regression-tests issue #1194:
// WriteSiprecRow used to pass the date as a string (the DuckDB Appender
// rejects it with "cannot cast string to time.Time", dropping the whole
// batch) and data_extra as a plain string (the Appender re-encodes it into a
// double-encoded JSON scalar that json_extract_string cannot read).
func TestWriteSiprecRowAppendsThroughRealAppender(t *testing.T) {
	db, err := sql.Open("duckdb", "")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE SCHEMA siprec_test"); err != nil {
		t.Fatal(err)
	}
	writer := &MultiTableWriter{
		db:       db,
		lakeName: "siprec_test",
		config:   Config{BatchSize: 1000},
		tables:   make(map[TableKey]*TableWriter),
		schemas:  GetTableSchemas(),
	}
	defer func() {
		for _, table := range writer.tables {
			if err := table.Close(); err != nil {
				t.Error(err)
			}
		}
	}()
	manager := &Manager{sharded: &ShardedWriter{shards: []*MultiTableWriter{writer}, count: 1}}

	// 23:59:46 at UTC-01:00 is 00:59:46 the next day in UTC: the stored date
	// must follow the UTC timestamp, not the sender's zone.
	ts := time.Date(2026, 12, 23, 23, 59, 46, 0, time.FixedZone("UTC-1", -3600))
	rows := []SiprecRow{
		{
			SessionID:  "sess-1",
			Caller:     "alice",
			Callee:     "bob",
			SrcIP:      "192.0.2.1",
			DstIP:      "192.0.2.2",
			SrcPort:    5060,
			DstPort:    5062,
			Method:     "INVITE",
			CseqMethod: "INVITE",
			CID:        "rs-call-1",
			NodeID:     "homer-128",
			Payload:    "INVITE sip:srs@example.org SIP/2.0",
			DataExtra:  map[string]any{"sip_call_id": "c1", "direction": "inbound"},
			Timestamp:  ts,
		},
		{
			SessionID:  "sess-1",
			Caller:     "alice",
			Callee:     "bob",
			SrcIP:      "192.0.2.1",
			DstIP:      "192.0.2.2",
			SrcPort:    5060,
			DstPort:    5062,
			Method:     "BYE",
			CseqMethod: "BYE",
			CID:        "rs-call-1",
			NodeID:     "homer-128",
			Payload:    "BYE sip:srs@example.org SIP/2.0",
			Timestamp:  ts,
		},
	}
	for _, row := range rows {
		if err := manager.WriteSiprecRow(row); err != nil {
			t.Fatal(err)
		}
	}

	key := TableKey{ProtoType: ProtoTypeSIP, SubType: SIPTypeSiprec}
	table := writer.GetTable(key)
	if table == nil {
		t.Fatal("no table writer created for the SIPREC table")
	}
	if err := table.flushBatch(); err != nil {
		t.Fatal(err)
	}
	table.flushSlotDirect(int(table.activeIdx.Load()), &writer.catalogMu)

	var total, objects, isupBodies int
	var date, timestamp string
	err = db.QueryRow(`SELECT count(*),
			count(*) FILTER (WHERE json_type(data_extra) = 'OBJECT'),
			count(*) FILTER (WHERE isup_body IS NOT NULL),
			min(CAST(date AS VARCHAR)), min(CAST(timestamp AS VARCHAR))
		FROM siprec_test.hep_proto_1_siprec`).Scan(&total, &objects, &isupBodies, &date, &timestamp)
	if err != nil {
		t.Fatal(err)
	}
	if total != 2 {
		t.Fatalf("persisted %d rows, want 2", total)
	}
	if objects != 2 {
		t.Fatalf("%d rows store data_extra as a JSON object, want 2", objects)
	}
	if isupBodies != 0 {
		t.Fatalf("%d rows have a non-NULL isup_body, want 0", isupBodies)
	}
	if date != "2026-12-24" {
		t.Fatalf("date = %q, want 2026-12-24", date)
	}
	if timestamp != "2026-12-24 00:59:46" {
		t.Fatalf("timestamp = %q, want 2026-12-24 00:59:46", timestamp)
	}

	var srcPort, dstPort int
	var method, cid, callID string
	err = db.QueryRow(`SELECT src_port, dst_port, method, cid,
			json_extract_string(data_extra, '$.sip_call_id')
		FROM siprec_test.hep_proto_1_siprec WHERE method = 'INVITE'`).
		Scan(&srcPort, &dstPort, &method, &cid, &callID)
	if err != nil {
		t.Fatal(err)
	}
	if srcPort != 5060 || dstPort != 5062 {
		t.Fatalf("ports = %d -> %d, want 5060 -> 5062", srcPort, dstPort)
	}
	if method != "INVITE" || cid != "rs-call-1" {
		t.Fatalf("method = %q, cid = %q, want INVITE and rs-call-1", method, cid)
	}
	if callID != "c1" {
		t.Fatalf("json_extract_string(data_extra, '$.sip_call_id') = %q, want c1", callID)
	}
}
