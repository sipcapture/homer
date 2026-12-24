// Copyright (C) 2026 Homer Server Contributors
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package ducklake

import (
	"database/sql"
	"sync"
	"testing"
	"time"

	_ "github.com/duckdb/duckdb-go/v2"
)

// WriteSiprecRow only queues the row. The appender converts the values later,
// so the row has to be flushed to see whether every column has the right type.
func TestWriteSiprecRowReachesTable(t *testing.T) {
	db, err := sql.Open("duckdb", "")
	if err != nil {
		t.Skipf("duckdb unavailable: %v", err)
	}
	defer db.Close()

	key := TableKey{ProtoType: ProtoTypeSIP, SubType: SIPTypeSiprec}
	tw, err := NewTableWriter(db, "memory", GetTableSchemas()[key], 10, &sync.Mutex{})
	if err != nil {
		t.Fatalf("NewTableWriter: %v", err)
	}
	mtw := &MultiTableWriter{db: db, tables: map[TableKey]*TableWriter{key: tw}}
	m := &Manager{sharded: &ShardedWriter{shards: []*MultiTableWriter{mtw}, count: 1}}

	// 23:30 on 23 December in UTC-5 is already 24 December in UTC.
	ts := time.Date(2026, 12, 23, 23, 30, 0, 0, time.FixedZone("UTC-5", -5*60*60))
	rows := []SiprecRow{
		{
			SessionID: "call-1", Caller: "alice", Callee: "bob",
			SrcIP: "192.0.2.1", DstIP: "192.0.2.2", SrcPort: 5060, DstPort: 5062,
			Method: "INVITE", CseqMethod: "INVITE", CID: "cid-1", NodeID: "node-1",
			Payload:   "INVITE sip:srs@192.0.2.2 SIP/2.0\r\n\r\n",
			DataExtra: map[string]any{"recording_id": "rs-1"},
			Timestamp: ts,
		},
		{SessionID: "call-1", ResponseCode: "200", CseqMethod: "INVITE", Timestamp: ts},
	}
	for i, row := range rows {
		if err := m.WriteSiprecRow(row); err != nil {
			t.Fatalf("WriteSiprecRow %d: %v", i, err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("flush: %v", err)
	}

	var n int
	if err := db.QueryRow("SELECT count(*) FROM " + tw.tableFQN).Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != len(rows) {
		t.Fatalf("rows = %d, want %d", n, len(rows))
	}

	var objects int
	if err := db.QueryRow("SELECT count(*) FROM " + tw.tableFQN + " WHERE json_type(data_extra) = 'OBJECT'").Scan(&objects); err != nil {
		t.Fatalf("json_type: %v", err)
	}
	if objects != len(rows) {
		t.Errorf("rows with a JSON object in data_extra = %d, want %d", objects, len(rows))
	}

	var date, stamp, caller string
	var recording sql.NullString
	var dstPort int
	if err := db.QueryRow("SELECT date::VARCHAR, timestamp::VARCHAR, caller, dst_port, json_extract_string(data_extra, '$.recording_id') FROM "+
		tw.tableFQN+" WHERE method = 'INVITE'").Scan(&date, &stamp, &caller, &dstPort, &recording); err != nil {
		t.Fatalf("read back: %v", err)
	}
	if date != "2026-12-24" || stamp != "2026-12-24 04:30:00" {
		t.Errorf("date = %q, timestamp = %q, want 2026-12-24 and 2026-12-24 04:30:00", date, stamp)
	}
	if caller != "alice" || dstPort != 5062 || recording.String != "rs-1" {
		t.Errorf("caller = %q, dst_port = %d, recording_id = %q, want alice, 5062 and rs-1", caller, dstPort, recording.String)
	}
}
