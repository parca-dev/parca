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

	"github.com/apache/arrow-go/v18/arrow"
	"golang.org/x/sync/errgroup"
)

type mergeRange struct {
	start int64
	end   int64
}

// splitMergeRange partitions the closed request range. At internal boundaries,
// [a, b) is represented by the inclusive nanosecond bounds [a, b-1].
func splitMergeRange(start, end int64, count int) []mergeRange {
	if count <= 1 || end <= start {
		return []mergeRange{{start, end}}
	}

	distance := uint64(end) - uint64(start)
	if distance < uint64(count-1) {
		count = int(distance) + 1
	}
	width, extra := distance/uint64(count), distance%uint64(count)
	ranges := make([]mergeRange, count)
	for i := range ranges[:count-1] {
		next := start + int64(width)
		if uint64(i) < extra {
			next++
		}
		ranges[i] = mergeRange{start, next - 1}
		start = next
	}
	ranges[count-1] = mergeRange{start, end}
	return ranges
}

func (q *Querier) mergeRanges(
	ctx context.Context,
	start, end int64,
	run func(context.Context, mergeRange) ([]arrow.RecordBatch, error),
) ([]arrow.RecordBatch, error) {
	if q.mergeSlots == nil {
		return run(ctx, mergeRange{start, end})
	}

	ranges := splitMergeRange(start, end, cap(q.mergeSlots))
	records := make([][]arrow.RecordBatch, len(ranges))
	group, ctx := errgroup.WithContext(ctx)
	for i, r := range ranges {
		group.Go(func() error {
			select {
			case q.mergeSlots <- struct{}{}:
				defer func() { <-q.mergeSlots }()
			case <-ctx.Done():
				return ctx.Err()
			}
			var err error
			records[i], err = run(ctx, r)
			return err
		})
	}
	err := group.Wait()
	var combined []arrow.RecordBatch
	for _, batch := range records {
		combined = append(combined, batch...)
	}
	if err != nil {
		for _, record := range combined {
			record.Release()
		}
		return nil, err
	}
	return combined, nil
}
