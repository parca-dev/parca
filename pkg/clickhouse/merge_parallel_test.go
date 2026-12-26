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
	"math"
	"sync"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/go-kit/log"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/trace/noop"
	"google.golang.org/protobuf/proto"

	pb "github.com/parca-dev/parca/gen/proto/go/parca/query/v1alpha1"
	"github.com/parca-dev/parca/pkg/kv"
	"github.com/parca-dev/parca/pkg/parcacol"
	"github.com/parca-dev/parca/pkg/profile"
	queryapi "github.com/parca-dev/parca/pkg/query"
)

func TestSplitMergeRangePreservesInclusiveBounds(t *testing.T) {
	for _, tc := range []struct {
		name  string
		start int64
		end   int64
		count int
		want  []mergeRange
	}{
		{"one", 0, 9, 1, []mergeRange{{0, 9}}},
		{"even", 0, 10, 2, []mergeRange{{0, 4}, {5, 10}}},
		{"uneven", 0, 10, 3, []mergeRange{{0, 3}, {4, 6}, {7, 10}}},
		{"one nanosecond", 6, 6, 3, []mergeRange{{6, 6}}},
		{"fewer timestamps than ranges", -2, 0, 8, []mergeRange{{-2, -2}, {-1, -1}, {0, 0}}},
		{"maximum endpoint", math.MaxInt64 - 2, math.MaxInt64, 2, []mergeRange{{math.MaxInt64 - 2, math.MaxInt64 - 2}, {math.MaxInt64 - 1, math.MaxInt64}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, splitMergeRange(tc.start, tc.end, tc.count))
		})
	}
}

type parallelMergeConn struct {
	driver.Conn
	mu     sync.Mutex
	ranges []mergeRange
}

func (*parallelMergeConn) Stats() driver.Stats {
	return driver.Stats{MaxOpenConns: 4}
}

func (c *parallelMergeConn) Query(_ context.Context, _ string, args ...any) (driver.Rows, error) {
	r := mergeRange{args[len(args)-2].(int64), args[len(args)-1].(int64)}
	c.mu.Lock()
	c.ranges = append(c.ranges, r)
	c.mu.Unlock()

	var value int64
	for _, point := range []struct{ time, value int64 }{{100, 1}, {102, 2}, {103, 4}, {106, 8}} {
		if r.start <= point.time && point.time <= r.end {
			value += point.value
		}
	}
	return &parallelMergeRows{value: value}, nil
}

type parallelMergeRows struct {
	driver.Rows
	read  bool
	value int64
}

func (r *parallelMergeRows) Next() bool {
	if r.read {
		return false
	}
	r.read = true
	return true
}

func (*parallelMergeRows) Close() error { return nil }
func (*parallelMergeRows) Err() error   { return nil }

func (r *parallelMergeRows) Scan(dest ...any) error {
	*dest[0].(*[]uint64) = []uint64{42}
	*dest[1].(*[]uint64) = []uint64{0}
	*dest[2].(*[]uint64) = []uint64{100}
	*dest[3].(*[]uint64) = []uint64{0}
	*dest[4].(*[]string) = []string{"app"}
	*dest[5].(*[]string) = []string{""}
	*dest[6].(*[]int64) = []int64{21}
	*dest[7].(*[]string) = []string{"work"}
	*dest[8].(*[]string) = []string{"work"}
	*dest[9].(*[]string) = []string{"work.go"}
	*dest[10].(*[]int64) = []int64{20}
	*dest[11].(*int64) = r.value
	*dest[14].(*int64) = 1
	return nil
}

func TestParallelMergeSumsRepeatedStacksInReports(t *testing.T) {
	ctx := t.Context()
	mem := memory.NewCheckedAllocator(memory.NewGoAllocator())
	t.Cleanup(func() { mem.AssertSize(t, 0) })
	tracer := noop.NewTracerProvider().Tracer("test")
	converter := parcacol.NewArrowToProfileConverter(tracer, kv.NewKeyMaker())

	merge := func(parallelism int) (profile.Profile, []mergeRange) {
		conn := &parallelMergeConn{}
		q := NewQuerier(&Client{conn: conn}, log.NewNopLogger(), tracer, mem, nil, WithMergeParallelism(parallelism))
		p, err := q.QueryMerge(ctx, "cpu:samples:count:cpu:nanoseconds:delta", time.Unix(0, 100), time.Unix(0, 106), nil, false, "")
		require.NoError(t, err)
		t.Cleanup(func() {
			for _, r := range p.Samples {
				r.Release()
			}
		})
		return p, conn.ranges
	}

	serial, serialRanges := merge(1)
	parallel, parallelRanges := merge(20)
	require.Equal(t, []mergeRange{{100, 106}}, serialRanges)
	require.ElementsMatch(t, []mergeRange{{100, 102}, {103, 106}}, parallelRanges)
	require.Len(t, parallel.Samples, 2)
	require.Equal(t, serial.Meta, parallel.Meta)

	for _, typ := range []pb.QueryRequest_ReportType{
		pb.QueryRequest_REPORT_TYPE_FLAMEGRAPH_ARROW,
		pb.QueryRequest_REPORT_TYPE_TOP,
		pb.QueryRequest_REPORT_TYPE_TABLE_ARROW,
		pb.QueryRequest_REPORT_TYPE_PPROF,
	} {
		t.Run(typ.String(), func(t *testing.T) {
			one, err := queryapi.RenderReport(ctx, tracer, serial, typ, 0, 0, []string{"function_name"}, nil, mem, converter, nil, "", false)
			require.NoError(t, err)
			many, err := queryapi.RenderReport(ctx, tracer, parallel, typ, 0, 0, []string{"function_name"}, nil, mem, converter, nil, "", false)
			require.NoError(t, err)
			require.True(t, proto.Equal(one, many), "reports differ")
			if typ == pb.QueryRequest_REPORT_TYPE_PPROF {
				pprof, err := queryapi.GenerateFlatPprof(ctx, false, parallel)
				require.NoError(t, err)
				require.Len(t, pprof.Sample, 1)
				require.Equal(t, []int64{15}, pprof.Sample[0].Value)
			} else {
				require.Equal(t, int64(15), many.Total)
			}
		})
	}
}

func TestParallelMergeCancelsOtherRangesOnFailure(t *testing.T) {
	q := &Querier{mergeSlots: make(chan struct{}, 2)}
	started := make(chan struct{})
	cancelled := make(chan struct{})
	wantErr := errors.New("query failed")
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	records, err := q.mergeRanges(ctx, 0, 10, func(ctx context.Context, r mergeRange) ([]arrow.RecordBatch, error) {
		if r.start == 0 {
			close(started)
			<-ctx.Done()
			close(cancelled)
			return nil, ctx.Err()
		}
		select {
		case <-started:
			return nil, wantErr
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})
	require.ErrorIs(t, err, wantErr)
	require.Empty(t, records)
	select {
	case <-cancelled:
	default:
		t.Fatal("the other range was not cancelled")
	}
}
