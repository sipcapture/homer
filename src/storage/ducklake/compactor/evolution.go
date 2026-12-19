package compactor

import (
	"fmt"
	"regexp"
	"strconv"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/extensions"
)

// completeSchema checks every input before projecting missing fields to NULL.
// An entire batch can predate an ADD COLUMN, even in a mixed partition. In
// that case there is no input field to copy, so use the DuckLake type and ID.
func completeSchema(inputs []*arrow.Schema, columns []catalogColumn) (*arrow.Schema, error) {
	union, err := unifyArrowSchemas(inputs)
	if err != nil || len(columns) == 0 {
		return union, err
	}

	present, err := countCatalogFields(inputs, columns)
	if err != nil {
		return nil, err
	}
	fields := union.Fields()
	for _, c := range columns {
		n := present[c.name]
		if n == len(inputs) {
			continue
		}
		if c.partition && n == 0 {
			// Hive registration supplies the partition value from the path.
			continue
		}
		if c.partition || !c.canPad {
			return nil, fmt.Errorf("cannot fill missing column %q with NULL", c.name)
		}
		var idx int
		if n > 0 {
			// Preserve the actual writer type when at least one file has it.
			idx = union.FieldIndices(c.name)[0]
		} else {
			dt, err := paddingType(c.typeName)
			if err != nil {
				return nil, fmt.Errorf("missing column %q: %w", c.name, err)
			}
			idx = len(fields)
			fields = append(fields, arrow.Field{Name: c.name, Type: dt})
		}
		fields[idx].Nullable = true
		md := fields[idx].Metadata.ToMap()
		md["PARQUET:field_id"] = strconv.Itoa(int(c.id))
		fields[idx].Metadata = arrow.MetadataFrom(md)
	}
	if len(fields) == 0 {
		return nil, fmt.Errorf("no physical fields left after schema projection")
	}
	md := union.Metadata()
	return arrow.NewSchema(fields, &md), nil
}

// Do not treat a rename or a dropped and re-added name as a new field.
// For external files without IDs we need an unambiguous match by name.
func countCatalogFields(inputs []*arrow.Schema, columns []catalogColumn) (map[string]int, error) {
	byID := make(map[string]string, len(columns))
	byName := make(map[string]string, len(columns))
	for _, c := range columns {
		id := strconv.Itoa(int(c.id))
		byID[id], byName[c.name] = c.name, id
	}
	present := make(map[string]int, len(columns))
	for _, in := range inputs {
		for i := 0; i < in.NumFields(); i++ {
			f := in.Field(i)
			if len(in.FieldIndices(f.Name)) != 1 {
				return nil, fmt.Errorf("duplicate column %q", f.Name)
			}
			if id, ok := f.Metadata.GetValue("PARQUET:field_id"); ok && id != "-1" {
				if name, ok := byID[id]; ok && name != f.Name {
					return nil, fmt.Errorf("field ID %s renamed from %q to %q", id, f.Name, name)
				}
				if want, ok := byName[f.Name]; ok && want != id {
					return nil, fmt.Errorf("column %q has field ID %s, expected %s", f.Name, id, want)
				}
			} else if _, ok := byName[f.Name]; !ok {
				return nil, fmt.Errorf("unmapped column %q without a field ID", f.Name)
			}
			present[f.Name]++
		}
	}
	return present, nil
}

// These are DuckLake catalog types, not SQL spellings. Only synthesize
// scalar types with a known Parquet representation. In particular, a struct
// would require its child definitions and IDs as well.
var paddingTypes = map[string]arrow.DataType{
	"boolean":      arrow.FixedWidthTypes.Boolean,
	"int8":         arrow.PrimitiveTypes.Int8,
	"int16":        arrow.PrimitiveTypes.Int16,
	"int32":        arrow.PrimitiveTypes.Int32,
	"int64":        arrow.PrimitiveTypes.Int64,
	"uint8":        arrow.PrimitiveTypes.Uint8,
	"uint16":       arrow.PrimitiveTypes.Uint16,
	"uint32":       arrow.PrimitiveTypes.Uint32,
	"uint64":       arrow.PrimitiveTypes.Uint64,
	"float32":      arrow.PrimitiveTypes.Float32,
	"float64":      arrow.PrimitiveTypes.Float64,
	"date":         arrow.FixedWidthTypes.Date32,
	"time":         arrow.FixedWidthTypes.Time64us,
	"timestamp":    &arrow.TimestampType{Unit: arrow.Microsecond},
	"timestamp_s":  &arrow.TimestampType{Unit: arrow.Microsecond}, // DuckLake writes TIMESTAMP_S as micros.
	"timestamp_ms": &arrow.TimestampType{Unit: arrow.Millisecond},
	"timestamp_ns": &arrow.TimestampType{Unit: arrow.Nanosecond},
	"timestamptz":  arrow.FixedWidthTypes.Timestamp_us,
	"varchar":      arrow.BinaryTypes.String,
	"blob":         arrow.BinaryTypes.Binary,
	"uuid":         extensions.NewUUIDType(),
}

var decimalType = regexp.MustCompile(`^decimal\(([0-9]{1,2}),\s*([0-9]{1,2})\)$`)

func paddingType(name string) (arrow.DataType, error) {
	if dt, ok := paddingTypes[name]; ok {
		return dt, nil
	}
	if name == "json" {
		return extensions.NewJSONType(arrow.BinaryTypes.String)
	}
	if match := decimalType.FindStringSubmatch(name); match != nil {
		precision, perr := strconv.ParseInt(match[1], 10, 8)
		scale, serr := strconv.ParseInt(match[2], 10, 8)
		if perr == nil && serr == nil && precision > 0 && precision <= 38 && scale >= 0 && scale <= precision {
			return &arrow.Decimal128Type{Precision: int32(precision), Scale: int32(scale)}, nil
		}
	}
	return nil, fmt.Errorf("unsupported DuckLake type %q for NULL padding", name)
}
