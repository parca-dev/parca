// Copyright 2024-2026 The Parca Authors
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

package clickhouse

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/compute"
	"github.com/apache/arrow-go/v18/arrow/compute/exec"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"golang.org/x/sync/errgroup"

	"github.com/parca-dev/parca/pkg/profile"
)

const mergeLocationTuple = "arrayZip(" +
	ColStacktraceAddress + ", " +
	ColStacktraceMappingStart + ", " +
	ColStacktraceMappingLimit + ", " +
	ColStacktraceMappingOffset + ", " +
	ColStacktraceMappingFile + ", " +
	ColStacktraceMappingBuildID + ", " +
	ColStacktraceLineNumber + ", " +
	ColStacktraceFunctionName + ", " +
	ColStacktraceFunctionSystemName + ", " +
	ColStacktraceFunctionFilename + ", " +
	ColStacktraceFunctionStartLine + ")"

var errMergeLocationDictionary = errors.New("inconsistent merge location dictionary")

type mergeLocationSample struct {
	ids    []uint64
	value  int64
	period int64
}

type mergeLocationTable struct {
	record  arrow.RecordBatch
	indices map[uint64]int32
}

func (q *Querier) queryCompactMerge(
	ctx context.Context,
	where string,
	args []any,
	groupByLabels string,
	invertCallStacks bool,
	loadLocations func() (*mergeLocationTable, error),
) ([]arrow.RecordBatch, error) {
	samples, err := q.queryMergeLocationSamples(ctx, where, args, groupByLabels)
	if err != nil || len(samples) == 0 {
		return nil, err
	}

	var locations *mergeLocationTable
	if slices.ContainsFunc(samples, func(s mergeLocationSample) bool { return len(s.ids) != 0 }) {
		locations, err = loadLocations()
		if err != nil {
			return nil, err
		}
	}

	record, err := q.mergeLocationRecord(ctx, samples, locations, invertCallStacks)
	if err != nil {
		return nil, err
	}
	return []arrow.RecordBatch{record}, nil
}

func (q *Querier) queryMergeLocationSamples(ctx context.Context, where string, args []any, groupByLabels string) ([]mergeLocationSample, error) {
	query := fmt.Sprintf(`
		SELECT arrayMap(location -> cityHash64(location), %s) AS location_ids,
			sum(value) AS value_sum, period
		FROM %s
		WHERE %s
		GROUP BY location_ids, period%s
	`, mergeLocationTuple, q.client.FullTableName(), where, groupByLabels)
	rows, err := q.client.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("query merge location IDs: %w", err)
	}
	defer rows.Close()

	var samples []mergeLocationSample
	for rows.Next() {
		var s mergeLocationSample
		if err := rows.Scan(&s.ids, &s.value, &s.period); err != nil {
			return nil, fmt.Errorf("scan merge location IDs: %w", err)
		}
		samples = append(samples, s)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read merge location IDs: %w", err)
	}
	return samples, nil
}

func (q *Querier) withMergeLocations(
	ctx context.Context,
	where string,
	args []any,
	run func(context.Context, func() (*mergeLocationTable, error)) ([]arrow.RecordBatch, error),
) ([]arrow.RecordBatch, error) {
	group, ctx := errgroup.WithContext(ctx)
	ready := make(chan struct{})
	var table *mergeLocationTable
	var tableErr error
	group.Go(func() error {
		defer close(ready)
		table, tableErr = q.queryMergeLocationTable(ctx, where, args)
		if errors.Is(tableErr, errMergeLocationDictionary) {
			return nil
		}
		return tableErr
	})

	var records []arrow.RecordBatch
	group.Go(func() error {
		var err error
		records, err = run(ctx, func() (*mergeLocationTable, error) {
			select {
			case <-ready:
				return table, tableErr
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		})
		return err
	})

	err := group.Wait()
	if table != nil {
		table.record.Release()
	}
	if err != nil {
		for _, record := range records {
			record.Release()
		}
		return nil, err
	}
	return records, nil
}

func (q *Querier) queryMergeLocationTable(ctx context.Context, where string, args []any) (*mergeLocationTable, error) {
	query := fmt.Sprintf(`
		SELECT DISTINCT cityHash64(location) AS location_id, untuple(location)
		FROM %s
		ARRAY JOIN %s AS location
		WHERE %s
	`, q.client.FullTableName(), mergeLocationTuple, where)
	rows, err := q.client.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("query merge locations: %w", err)
	}
	defer rows.Close()

	var sample sampleData
	indices := make(map[uint64]int32)
	seen := make(map[uint64]mergeLocation)
	for rows.Next() {
		var id uint64
		var loc mergeLocation
		if err := rows.Scan(&id, &loc.address, &loc.mappingStart, &loc.mappingLimit, &loc.mappingOffset,
			&loc.mappingFile, &loc.mappingBuildID, &loc.lineNumber, &loc.functionName, &loc.functionSystemName,
			&loc.functionFilename, &loc.functionStartLine); err != nil {
			return nil, fmt.Errorf("scan merge location: %w", err)
		}
		if previous, ok := seen[id]; ok {
			if previous != loc {
				return nil, fmt.Errorf("%w: location ID %d matches different frames", errMergeLocationDictionary, id)
			}
			continue
		}
		seen[id] = loc
		indices[id] = int32(len(sample.addresses))
		loc.appendTo(&sample)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read merge locations: %w", err)
	}

	records, err := q.samplesToArrowRecords(ctx, []sampleData{sample}, false)
	if err != nil {
		return nil, err
	}
	return &mergeLocationTable{record: records[0], indices: indices}, nil
}

func (q *Querier) mergeLocationRecord(
	ctx context.Context,
	samples []mergeLocationSample,
	locations *mergeLocationTable,
	invertCallStacks bool,
) (arrow.RecordBatch, error) {
	w := profile.NewWriter(q.mem, nil)
	defer w.Release()
	indices := array.NewInt32Builder(q.mem)
	defer indices.Release()
	offsets := array.NewInt32Builder(q.mem)
	defer offsets.Release()
	offsets.Reserve(len(samples) + 1)
	for _, s := range samples {
		if len(s.ids) > math.MaxInt32-indices.Len() {
			return nil, errors.New("merge contains too many frames for an Arrow list")
		}
		offsets.Append(int32(indices.Len()))
		for i := range s.ids {
			frame := i
			if invertCallStacks {
				frame = len(s.ids) - 1 - i
			}
			id := s.ids[frame]
			index, ok := locations.indices[id]
			if !ok {
				return nil, fmt.Errorf("%w: location ID %d is missing", errMergeLocationDictionary, id)
			}
			indices.Append(index)
		}
		w.LocationsList.Append(true)
		w.Value.Append(s.value)
		w.Diff.Append(0)
		w.TimeNanos.Append(0)
		w.Period.Append(s.period)
	}

	record := w.RecordBuilder.NewRecordBatch()
	if indices.Len() == 0 {
		return record, nil
	}
	defer record.Release()
	offsets.Append(int32(indices.Len()))

	frameIndices := indices.NewInt32Array()
	defer frameIndices.Release()
	locationField := locations.record.Column(0).(*array.List)
	frames, err := takeMergeLocationFields(exec.WithAllocator(ctx, q.mem), locationField.ListValues().(*array.Struct), frameIndices)
	if err != nil {
		return nil, fmt.Errorf("gather Arrow merge locations: %w", err)
	}
	defer frames.Release()
	listOffsets := offsets.NewInt32Array()
	defer listOffsets.Release()
	data := array.NewData(locationField.DataType(), len(samples), []*memory.Buffer{nil, listOffsets.Data().Buffers()[1]}, []arrow.ArrayData{frames.Data()}, 0, 0)
	defer data.Release()
	stacktraces := array.NewListData(data)
	defer stacktraces.Release()

	return record.SetColumn(0, stacktraces)
}

// takeMergeLocationFields gathers only numeric values and dictionary indices.
// It shares the dictionary values across all stacks.
func takeMergeLocationFields(ctx context.Context, values *array.Struct, indices *array.Int32) (*array.Struct, error) {
	fields := make([]arrow.Array, values.NumField())
	defer func() {
		for _, field := range fields {
			if field != nil {
				field.Release()
			}
		}
	}()

	for i := range fields {
		var err error
		switch field := values.Field(i).(type) {
		case *array.Dictionary:
			var dictIndices arrow.Array
			dictIndices, err = compute.TakeArray(ctx, field.Indices(), indices)
			if err == nil {
				dictionary := array.MakeFromData(field.Data().Dictionary())
				fields[i] = array.NewDictionaryArray(field.DataType(), dictIndices, dictionary)
				dictionary.Release()
				dictIndices.Release()
			}
		case *array.List:
			fields[i], err = takeMergeLocationLines(ctx, field, indices)
		default:
			fields[i], err = compute.TakeArray(ctx, field, indices)
		}
		if err != nil {
			return nil, err
		}
	}
	return array.NewStructArrayWithFields(fields, values.DataType().(*arrow.StructType).Fields())
}

func takeMergeLocationLines(ctx context.Context, lines *array.List, indices *array.Int32) (*array.List, error) {
	mem := exec.GetAllocator(ctx)
	lineIndices := array.NewInt32Builder(mem)
	defer lineIndices.Release()
	offsets := array.NewInt32Builder(mem)
	defer offsets.Release()
	offsets.Reserve(indices.Len() + 1)
	valid := array.NewBooleanBuilder(mem)
	defer valid.Release()
	valid.Reserve(indices.Len())
	nulls := 0
	for _, index := range indices.Int32Values() {
		offsets.Append(int32(lineIndices.Len()))
		if lines.IsNull(int(index)) {
			valid.Append(false)
			nulls++
			continue
		}
		valid.Append(true)
		start, end := lines.ValueOffsets(int(index))
		if end-start > int64(math.MaxInt32-lineIndices.Len()) {
			return nil, errors.New("merge contains too many source lines for an Arrow list")
		}
		for j := start; j < end; j++ {
			lineIndices.Append(int32(j))
		}
	}
	offsets.Append(int32(lineIndices.Len()))

	selection := lineIndices.NewInt32Array()
	defer selection.Release()
	taken, err := takeMergeLocationFields(ctx, lines.ListValues().(*array.Struct), selection)
	if err != nil {
		return nil, err
	}
	defer taken.Release()

	offsetArray := offsets.NewInt32Array()
	defer offsetArray.Release()
	validArray := valid.NewBooleanArray()
	defer validArray.Release()
	data := array.NewData(lines.DataType(), indices.Len(), []*memory.Buffer{validArray.Data().Buffers()[1], offsetArray.Data().Buffers()[1]},
		[]arrow.ArrayData{taken.Data()}, nulls, 0)
	defer data.Release()
	return array.NewListData(data), nil
}

type mergeLocation struct {
	address            uint64
	mappingStart       uint64
	mappingLimit       uint64
	mappingOffset      uint64
	mappingFile        string
	mappingBuildID     string
	lineNumber         int64
	functionName       string
	functionSystemName string
	functionFilename   string
	functionStartLine  int64
}

func (l mergeLocation) appendTo(s *sampleData) {
	s.addresses = append(s.addresses, l.address)
	s.mappingStarts = append(s.mappingStarts, l.mappingStart)
	s.mappingLimits = append(s.mappingLimits, l.mappingLimit)
	s.mappingOffsets = append(s.mappingOffsets, l.mappingOffset)
	s.mappingFiles = append(s.mappingFiles, l.mappingFile)
	s.mappingBuildIDs = append(s.mappingBuildIDs, l.mappingBuildID)
	s.lineNumbers = append(s.lineNumbers, l.lineNumber)
	s.functionNames = append(s.functionNames, l.functionName)
	s.functionSystemNames = append(s.functionSystemNames, l.functionSystemName)
	s.functionFilenames = append(s.functionFilenames, l.functionFilename)
	s.functionStartLines = append(s.functionStartLines, l.functionStartLine)
}
