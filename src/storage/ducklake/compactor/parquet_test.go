package compactor

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/extensions"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/apache/arrow-go/v18/parquet"
	"github.com/apache/arrow-go/v18/parquet/compress"
	"github.com/apache/arrow-go/v18/parquet/file"
	"github.com/apache/arrow-go/v18/parquet/pqarrow"
	"github.com/apache/arrow-go/v18/parquet/schema"
)

func testSchema() *arrow.Schema {
	return arrow.NewSchema([]arrow.Field{
		{Name: "id", Type: arrow.PrimitiveTypes.Int64, Nullable: true},
		{Name: "val", Type: arrow.BinaryTypes.String, Nullable: true},
	}, nil)
}

func writeTestParquet(t *testing.T, path string, ids []int64, vals []string) {
	t.Helper()
	schema := testSchema()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	props := parquet.NewWriterProperties(parquet.WithCompression(compress.Codecs.Snappy))
	w, err := pqarrow.NewFileWriter(schema, f, props, pqarrow.DefaultWriterProps())
	if err != nil {
		t.Fatal(err)
	}
	b := array.NewRecordBuilder(memory.DefaultAllocator, schema)
	defer b.Release()
	b.Field(0).(*array.Int64Builder).AppendValues(ids, nil)
	sb := b.Field(1).(*array.StringBuilder)
	for _, v := range vals {
		sb.Append(v)
	}
	rec := b.NewRecord()
	defer rec.Release()
	if err := w.WriteBuffered(rec); err != nil {
		t.Fatal(err)
	}
	// pqarrow's Close flushes the footer and closes the underlying *os.File.
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
}

// TestMergeRealHomerParquet exercises the merge against real DuckLake-written
// Homer parquet (wide varchar/json/uint32/date columns) when present locally.
// Skipped in environments without the sample data.
func TestMergeRealHomerParquet(t *testing.T) {
	srcDir := "/data/homer/parquet/main/hep_proto_1_call/date=2026-05-30"
	entries, err := os.ReadDir(srcDir)
	if err != nil {
		t.Skipf("no real homer data at %s: %v", srcDir, err)
	}
	var srcs []string
	for _, e := range entries {
		if filepath.Ext(e.Name()) == ".parquet" {
			srcs = append(srcs, filepath.Join(srcDir, e.Name()))
			if len(srcs) == 3 {
				break
			}
		}
	}
	if len(srcs) < 2 {
		t.Skip("need at least 2 real parquet files")
	}

	var wantRows int64
	for _, s := range srcs {
		rdr, err := file.OpenParquetFile(s, false)
		if err != nil {
			t.Fatal(err)
		}
		wantRows += rdr.NumRows()
		_ = rdr.Close()
	}

	out := filepath.Join(t.TempDir(), "merged.parquet")
	mr, err := mergeParquetFiles(context.Background(), srcs, out, tableMeta{})
	if err != nil {
		t.Fatalf("merge real parquet: %v", err)
	}
	if mr.recordCount != wantRows {
		t.Errorf("merged rows = %d, want %d", mr.recordCount, wantRows)
	}
	rdr, err := file.OpenParquetFile(out, false)
	if err != nil {
		t.Fatal(err)
	}
	defer rdr.Close()
	if rdr.NumRows() != wantRows {
		t.Errorf("reopened rows = %d, want %d", rdr.NumRows(), wantRows)
	}
	t.Logf("merged %d real files -> %d bytes, %d rows, footer %d",
		len(srcs), mr.fileSizeBytes, mr.recordCount, mr.footerSize)
}

func TestMergeParquetFiles(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "a.parquet")
	b := filepath.Join(dir, "b.parquet")
	out := filepath.Join(dir, "out.parquet")

	writeTestParquet(t, a, []int64{0, 1, 2}, []string{"x", "y", "z"})
	writeTestParquet(t, b, []int64{3, 4}, []string{"p", "q"})

	mr, err := mergeParquetFiles(context.Background(), []string{a, b}, out, tableMeta{})
	if err != nil {
		t.Fatalf("mergeParquetFiles: %v", err)
	}
	if mr.recordCount != 5 {
		t.Errorf("recordCount = %d, want 5", mr.recordCount)
	}
	if mr.fileSizeBytes <= 0 {
		t.Errorf("fileSizeBytes = %d, want > 0", mr.fileSizeBytes)
	}

	// footer_size must match the trailer length recorded in the file.
	footer, err := readParquetFooterSize(out)
	if err != nil {
		t.Fatal(err)
	}
	if footer != mr.footerSize {
		t.Errorf("footerSize = %d, recomputed = %d", mr.footerSize, footer)
	}

	// Re-read the merged file and confirm all rows are present.
	rdr, err := file.OpenParquetFile(out, false)
	if err != nil {
		t.Fatal(err)
	}
	defer rdr.Close()
	if got := rdr.NumRows(); got != 5 {
		t.Errorf("merged NumRows = %d, want 5", got)
	}
}

// callLikeSchema mirrors hep_proto_1_call enough to hit the JSON retype path
// that used to panic on mixed writer versions (#1160): data_extra is JSON, and
// isup_body is the column added in a later release.
func callLikeSchema(withISUP bool) *arrow.Schema {
	jt, err := extensions.NewJSONType(arrow.BinaryTypes.String)
	if err != nil {
		panic(err)
	}
	fields := []arrow.Field{
		{Name: "id", Type: arrow.PrimitiveTypes.Int64, Nullable: true},
		{Name: "data_extra", Type: jt, Nullable: true},
	}
	if withISUP {
		fields = append(fields, arrow.Field{
			Name: "isup_body", Type: arrow.BinaryTypes.Binary, Nullable: true,
		})
	}
	return arrow.NewSchema(fields, nil)
}

func writeCallLikeParquet(t *testing.T, path string, withISUP bool, ids []int64, extras []string, bodies [][]byte) {
	t.Helper()
	schema := callLikeSchema(withISUP)
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	props := parquet.NewWriterProperties(
		parquet.WithCompression(compress.Codecs.Snappy),
		parquet.WithCreatedBy("homer-native-compactor"),
	)
	w, err := pqarrow.NewFileWriter(schema, f, props, pqarrow.DefaultWriterProps())
	if err != nil {
		t.Fatal(err)
	}
	b := array.NewRecordBuilder(memory.DefaultAllocator, schema)
	defer b.Release()
	b.Field(0).(*array.Int64Builder).AppendValues(ids, nil)
	jb := b.Field(1).(*array.ExtensionBuilder)
	for _, e := range extras {
		if err := jb.AppendValueFromString(e); err != nil {
			t.Fatal(err)
		}
	}
	if withISUP {
		bb := b.Field(2).(*array.BinaryBuilder)
		for _, body := range bodies {
			if body == nil {
				bb.AppendNull()
			} else {
				bb.Append(body)
			}
		}
	}
	rec := b.NewRecord()
	defer rec.Release()
	if err := w.WriteBuffered(rec); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
}

func callLikeColumns(id int32) []catalogColumn {
	return []catalogColumn{
		{id: 1, name: "id", typeName: "int64"},
		{id: 2, name: "data_extra", typeName: "json"},
		{id: id, name: "isup_body", typeName: "blob", canPad: true},
	}
}

// TestMergeParquetFilesSchemaEvolution is the #1160 regression: a date partition
// that holds files from two writer versions (without / with isup_body) must merge
// without panicking, filling the new column with nulls for older rows.
func TestMergeParquetFilesSchemaEvolution(t *testing.T) {
	dir := t.TempDir()
	oldPath := filepath.Join(dir, "old.parquet")
	newPath := filepath.Join(dir, "new.parquet")
	out := filepath.Join(dir, "out.parquet")

	writeCallLikeParquet(t, oldPath, false,
		[]int64{1, 2}, []string{`{"a":1}`, `{"a":2}`}, nil)
	writeCallLikeParquet(t, newPath, true,
		[]int64{3}, []string{`{"a":3}`}, [][]byte{[]byte("isup")})

	// Both orderings: old-first (writer starts without isup_body) and new-first.
	for _, srcs := range [][]string{
		{oldPath, newPath},
		{newPath, oldPath},
	} {
		out = filepath.Join(dir, "out-"+filepath.Base(srcs[0])+".parquet")
		mr, err := mergeParquetFiles(context.Background(), srcs, out, tableMeta{columns: callLikeColumns(19)})
		if err != nil {
			t.Fatalf("merge %v: %v", srcs, err)
		}
		if mr.recordCount != 3 {
			t.Fatalf("merge %v: recordCount=%d, want 3", srcs, mr.recordCount)
		}
		rdr, err := file.OpenParquetFile(out, false)
		if err != nil {
			t.Fatal(err)
		}
		if rdr.NumRows() != 3 {
			t.Errorf("merge %v: NumRows=%d, want 3", srcs, rdr.NumRows())
		}
		// Unified output must carry isup_body and keep JSON logical type on data_extra.
		names := map[string]bool{}
		var dataExtraJSON bool
		for i := 0; i < rdr.MetaData().Schema.NumColumns(); i++ {
			col := rdr.MetaData().Schema.Column(i)
			names[col.Name()] = true
			if col.Name() == "isup_body" && col.SchemaNode().FieldID() != 19 {
				t.Errorf("merge %v: wrong isup_body field ID: %d", srcs, col.SchemaNode().FieldID())
			}
			if col.Name() == "data_extra" {
				_, dataExtraJSON = col.LogicalType().(schema.JSONLogicalType)
			}
		}
		_ = rdr.Close()
		if !names["isup_body"] {
			t.Errorf("merge %v: output missing isup_body", srcs)
		}
		if !dataExtraJSON {
			t.Errorf("merge %v: data_extra lost JSON logical type", srcs)
		}
	}
}

func TestMergeLegacyOnlySIPBatch(t *testing.T) {
	for _, tc := range []struct {
		name string
		id   int32
	}{{"unmigrated", 0}, {"default", 16}, {"call", 19}} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			src, out := filepath.Join(dir, "old.parquet"), filepath.Join(dir, "out.parquet")
			writeCallLikeParquet(t, src, false, []int64{7, 7}, []string{"{}", "{}"}, nil)
			var columns []catalogColumn
			if tc.id != 0 {
				columns = callLikeColumns(tc.id)
			}
			if _, err := mergeParquetFiles(context.Background(), []string{src}, out, tableMeta{columns: columns}); err != nil {
				t.Fatal(err)
			}
			r, err := file.OpenParquetFile(out, false)
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			sc := r.MetaData().Schema
			if r.NumRows() != 2 {
				t.Fatalf("got %d rows, want both duplicates", r.NumRows())
			}
			if tc.id == 0 {
				if sc.NumColumns() != 2 {
					t.Fatal("added a column to an unmigrated table")
				}
				return
			}
			if sc.NumColumns() != 3 || sc.Column(2).Name() != "isup_body" ||
				sc.Column(2).SchemaNode().FieldID() != tc.id || sc.Column(2).PhysicalType() != parquet.Types.ByteArray {
				t.Fatalf("incorrect isup_body schema: %v", sc)
			}
			reader, err := pqarrow.NewFileReader(r, pqarrow.ArrowReadProperties{}, memory.DefaultAllocator)
			if err != nil {
				t.Fatal(err)
			}
			tbl, err := reader.ReadTable(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			defer tbl.Release()
			if tbl.Column(2).NullN() != 2 {
				t.Fatal("expected NULL, not empty byte strings")
			}
		})
	}
}

func TestMergeParquetFilesCleansPartialOutputOnError(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "a.parquet")
	writeTestParquet(t, a, []int64{1}, []string{"x"})
	missing := filepath.Join(dir, "missing.parquet")
	out := filepath.Join(dir, "out.parquet")

	_, err := mergeParquetFiles(context.Background(), []string{a, missing}, out, tableMeta{})
	if err == nil {
		t.Fatal("expected error for missing source")
	}
	if _, statErr := os.Stat(out); !os.IsNotExist(statErr) {
		t.Fatalf("partial output %s should have been removed after failed merge", out)
	}
	if !strings.Contains(err.Error(), "open") && !strings.Contains(err.Error(), "missing") {
		t.Errorf("error = %v, want open/missing", err)
	}
}

func TestUnifyArrowSchemasAppendsNewColumns(t *testing.T) {
	old := callLikeSchema(false)
	newer := callLikeSchema(true)
	got, err := unifyArrowSchemas([]*arrow.Schema{old, newer})
	if err != nil {
		t.Fatal(err)
	}
	if got.NumFields() != 3 {
		t.Fatalf("fields=%d, want 3", got.NumFields())
	}
	if got.Field(2).Name != "isup_body" {
		t.Errorf("Field(2)=%q, want isup_body", got.Field(2).Name)
	}
}

func TestCompleteSchemaRejectsUnsafePadding(t *testing.T) {
	field := func(name, id string) arrow.Field {
		return arrow.Field{Name: name, Type: arrow.BinaryTypes.String,
			Metadata: arrow.MetadataFrom(map[string]string{"PARQUET:field_id": id})}
	}
	empty := arrow.NewSchema(nil, nil)
	current := arrow.NewSchema([]arrow.Field{field("label", "2")}, nil)
	old := arrow.NewSchema([]arrow.Field{field("old", "2")}, nil)
	unknown := arrow.NewSchema([]arrow.Field{field("old", "-1")}, nil)
	reused := arrow.NewSchema([]arrow.Field{field("label", "1")}, nil)
	dup := arrow.NewSchema([]arrow.Field{field("label", "2"), field("label", "2")}, nil)
	label := catalogColumn{id: 2, name: "label", typeName: "varchar", canPad: true}
	for _, tc := range []struct {
		name   string
		inputs []*arrow.Schema
		col    catalogColumn
		want   string
	}{
		{"required", []*arrow.Schema{empty}, catalogColumn{id: 2, name: "label", typeName: "varchar"}, "cannot fill"},
		{"partition", []*arrow.Schema{current, empty}, catalogColumn{id: 2, name: "label", partition: true, canPad: true}, "cannot fill"},
		{"renamed", []*arrow.Schema{old}, label, "renamed"},
		{"unknown legacy name", []*arrow.Schema{unknown}, label, "unmapped"},
		{"reused name", []*arrow.Schema{current, reused}, label, "expected 2"},
		{"duplicate", []*arrow.Schema{dup, empty}, label, "duplicate"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := completeSchema(tc.inputs, []catalogColumn{tc.col}); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want error containing %q, got %v", tc.want, err)
			}
		})
	}
}

func TestCompleteSchemaPreservesPresentAndHiveFields(t *testing.T) {
	columns := []catalogColumn{
		{id: 1, name: "d", typeName: "date", partition: true},
		{id: 2, name: "id", typeName: "int64"},
		{id: 3, name: "val", typeName: "varchar"},
	}
	got, err := completeSchema([]*arrow.Schema{testSchema(), testSchema()}, columns)
	if err != nil || !got.Equal(testSchema()) {
		t.Fatalf("expected unchanged fields and no synthetic partition column: %v, %v", got, err)
	}
}

func TestMergeRejectsUnknownPaddingBeforeWrite(t *testing.T) {
	dir := t.TempDir()
	src, out := filepath.Join(dir, "in.parquet"), filepath.Join(dir, "out.parquet")
	writeTestParquet(t, src, []int64{7}, []string{"x"})
	for _, typ := range []string{"struct", "time_ns", "int128", "decimal(39,1)", "decimal(4,5)", "unknown"} {
		columns := []catalogColumn{
			{id: 1, name: "id"}, {id: 2, name: "val"},
			{id: 3, name: "missing", typeName: typ, canPad: true},
		}
		_, err := mergeParquetFiles(t.Context(), []string{src}, out, tableMeta{columns: columns})
		if err == nil || !strings.Contains(err.Error(), typ) {
			t.Fatalf("expected rejection of %q, got %v", typ, err)
		}
		if _, err := os.Stat(out); !os.IsNotExist(err) {
			t.Fatalf("unexpected output for %q: %v", typ, err)
		}
	}
}

func TestPaddingTypeDecimal(t *testing.T) {
	for _, tc := range []struct {
		name      string
		precision int32
		scale     int32
		wantErr   bool
	}{
		{"decimal(18,3)", 18, 3, false},
		{"decimal(38,38)", 38, 38, false},
		{"decimal(1,0)", 1, 0, false},
		{"decimal(0,0)", 0, 0, true},
		{"decimal(39,1)", 0, 0, true},
		{"decimal(4,5)", 0, 0, true},
		{"decimal(99,99)", 0, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := paddingType(tc.name)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("paddingType(%q) succeeded, want error", tc.name)
				}
				return
			}
			if err != nil {
				t.Fatalf("paddingType(%q): %v", tc.name, err)
			}
			dt, ok := got.(*arrow.Decimal128Type)
			if !ok {
				t.Fatalf("paddingType(%q) type %T, want *arrow.Decimal128Type", tc.name, got)
			}
			if dt.Precision != tc.precision || dt.Scale != tc.scale {
				t.Fatalf("paddingType(%q) precision=%d scale=%d, want %d/%d",
					tc.name, dt.Precision, dt.Scale, tc.precision, tc.scale)
			}
		})
	}
}

func TestRefuseReusedNameWithoutFieldID(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "external.parquet")
	writeTestParquet(t, path, []int64{1}, []string{"old"})
	meta := tableMeta{
		columns: []catalogColumn{{id: 1, name: "id"}, {id: 3, name: "val", canPad: true}},
		retired: map[string][]int32{"val": {2}},
	}
	r, err := file.OpenParquetFile(path, false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, _, err := meta.inputSchema(r); err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("expected refusal of ambiguous column, got %v", err)
	}
}

func TestRefuseEmptyPhysicalSchema(t *testing.T) {
	columns := []catalogColumn{{id: 1, name: "d", typeName: "date", partition: true}}
	if _, err := completeSchema([]*arrow.Schema{arrow.NewSchema(nil, nil)}, columns); err == nil {
		t.Fatal("cannot represent a row count without any output fields")
	}
}
