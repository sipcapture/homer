package compactor

import (
	"context"
	"fmt"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/parquet/file"
)

// preflightPartition checks later batches before the first merge. The first
// batch already validates its inputs before opening its writer. Share footer
// reads with the size guard and retain at most one batch of schemas.
func preflightPartition(ctx context.Context, opts Options, meta tableMeta, files []sourceFile, batches [][]int) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("parquet preflight panic: %v", r)
		}
	}()
	for i, batch := range batches {
		checkSchema := i > 0 && len(meta.columns) != 0
		if !checkSchema && opts.MaxRowGroupBytes <= 0 {
			continue
		}
		var inputs []*arrow.Schema
		for _, idx := range batch {
			if err := ctx.Err(); err != nil {
				return err
			}
			f := files[idx]
			path := tableFileAbs(opts.DataPath, meta.tablePath, f.path, f.pathIsRel)
			sc, err := inspectFooter(path, opts.MaxRowGroupBytes, meta, checkSchema)
			if err != nil {
				return fmt.Errorf("%s: %w", path, err)
			}
			if checkSchema {
				inputs = append(inputs, sc)
			}
		}
		if checkSchema {
			if _, err := completeSchema(inputs, meta.columns); err != nil {
				return fmt.Errorf("batch %d: %w", i+1, err)
			}
		}
	}
	return nil
}

func inspectFooter(path string, budget int64, meta tableMeta, checkSchema bool) (*arrow.Schema, error) {
	r, err := file.OpenParquetFile(path, false)
	if err != nil {
		if budget > 0 {
			return nil, fmt.Errorf("%w: %w", errRowGroupBudget, err)
		}
		return nil, err
	}
	defer r.Close()
	if budget > 0 {
		for i := 0; i < r.NumRowGroups(); i++ {
			if size := r.MetaData().RowGroup(i).TotalByteSize(); size > budget {
				return nil, fmt.Errorf("%w: row group %d has %d bytes, budget %d", errRowGroupBudget, i, size, budget)
			}
		}
	}
	if !checkSchema {
		return nil, nil
	}
	sc, _, err := meta.inputSchema(r)
	return sc, err
}
