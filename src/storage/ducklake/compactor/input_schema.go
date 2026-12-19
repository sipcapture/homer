package compactor

import (
	"fmt"
	"slices"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/parquet/file"
	"github.com/apache/arrow-go/v18/parquet/pqarrow"
)

// inputSchema filters retired fields before type unification, encoding
// detection and row reads. An old ID must never supply data for a new field
// of the same name. Only a confirmed (name, ID) pair can be discarded.
func (meta tableMeta) inputSchema(r *file.Reader) (*arrow.Schema, []int, error) {
	md := r.MetaData()
	sc, err := pqarrow.FromParquet(md.Schema, &pqarrow.ArrowReadProperties{}, md.KeyValueMetadata())
	if err != nil {
		return nil, nil, err
	}
	root := md.Schema.Root()
	if root.NumFields() != sc.NumFields() {
		return nil, nil, fmt.Errorf("ambiguous top-level parquet fields")
	}
	drop := make(map[string]bool)
	for i := 0; i < root.NumFields(); i++ {
		node := root.Field(i)
		name := node.Name()
		ids := meta.retired[name]
		if len(ids) == 0 {
			continue
		}
		if sc.Field(i).Name != name || len(sc.FieldIndices(name)) != 1 || node.FieldID() < 0 {
			return nil, nil, fmt.Errorf("ambiguous column %q after DROP COLUMN", name)
		}
		if slices.Contains(ids, node.FieldID()) {
			drop[name] = true
			continue
		}
		if !slices.ContainsFunc(meta.columns, func(c catalogColumn) bool {
			return c.name == name && c.id == node.FieldID()
		}) {
			return nil, nil, fmt.Errorf("unknown field ID %d for historical column %q", node.FieldID(), name)
		}
	}
	if len(drop) > 0 {
		fields := make([]arrow.Field, 0, sc.NumFields()-len(drop))
		for _, f := range sc.Fields() {
			if !drop[f.Name] {
				fields = append(fields, f)
			}
		}
		metadata := sc.Metadata()
		sc = arrow.NewSchema(fields, &metadata)
	}
	// ReadRowGroups takes physical leaf indices, not Arrow field indices.
	cols := make([]int, 0, md.Schema.NumColumns())
	for i := 0; i < md.Schema.NumColumns(); i++ {
		if len(drop) == 0 || !drop[md.Schema.ColumnRoot(i).Name()] {
			cols = append(cols, i)
		}
	}
	return sc, cols, nil
}
