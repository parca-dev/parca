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
	"encoding/base64"
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/go-kit/log"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/trace/noop"

	metapb "github.com/parca-dev/parca/gen/proto/go/parca/metastore/v1alpha1"
	"github.com/parca-dev/parca/pkg/profile"
	"github.com/parca-dev/parca/pkg/symbolizer"
)

type locationMergeConn struct {
	driver.Conn
	compact     [][]any
	table       [][]any
	legacy      [][]any
	mu          sync.Mutex
	queries     []string
	beforeQuery func(context.Context, string, []any) error
}

func (c *locationMergeConn) Query(ctx context.Context, query string, args ...any) (driver.Rows, error) {
	c.mu.Lock()
	c.queries = append(c.queries, query)
	c.mu.Unlock()
	if c.beforeQuery != nil {
		if err := c.beforeQuery(ctx, query, args); err != nil {
			return nil, err
		}
	}
	switch {
	case strings.Contains(query, "GROUP BY location_ids"):
		return &locationMergeRows{data: c.compact}, nil
	case strings.Contains(query, "SELECT DISTINCT cityHash64"):
		return &locationMergeRows{data: c.table}, nil
	default:
		return &locationMergeRows{data: c.legacy}, nil
	}
}

type locationMergeRows struct {
	driver.Rows
	data [][]any
	row  int
}

func (r *locationMergeRows) Next() bool {
	r.row++
	return r.row <= len(r.data)
}

func (r *locationMergeRows) Scan(dest ...any) error {
	for i, value := range r.data[r.row-1] {
		reflect.ValueOf(dest[i]).Elem().Set(reflect.ValueOf(value))
	}
	return nil
}

func (*locationMergeRows) Close() error { return nil }
func (*locationMergeRows) Err() error   { return nil }

type mergeLocationSymbolizer struct{}

func (mergeLocationSymbolizer) Symbolize(_ context.Context, req symbolizer.SymbolizationRequest) error {
	for _, mapping := range req.Mappings {
		for _, loc := range mapping.Locations {
			loc.Lines = []profile.LocationLine{
				{Line: 12, Function: &metapb.Function{Name: "inlined", SystemName: "inlined_impl", Filename: "native.c", StartLine: 9}},
				{Line: 29, Function: &metapb.Function{Name: "native", SystemName: "native_impl", Filename: "native.c", StartLine: 21}},
			}
		}
	}
	return nil
}

func TestCompactMergeMatchesFullStackRecords(t *testing.T) {
	ctx := t.Context()
	mem := memory.NewCheckedAllocator(memory.NewGoAllocator())
	t.Cleanup(func() { mem.AssertSize(t, 0) })

	stored := mergeLocation{1, 0, 10, 0, "app", "app-id", 10, "work", "_work", "work.go", 8}
	variant := stored
	variant.lineNumber++
	native := mergeLocation{20, 10, 30, 5, "native", "native-id", 0, "", "", "", 0}
	unresolved := mergeLocation{40, 30, 50, 10, "unknown", "", 0, "", "", "", 0}
	locationRow := func(id uint64, l mergeLocation) []any {
		return []any{id, l.address, l.mappingStart, l.mappingLimit, l.mappingOffset, l.mappingFile, l.mappingBuildID,
			l.lineNumber, l.functionName, l.functionSystemName, l.functionFilename, l.functionStartLine}
	}
	stackRow := func(value, period int64, locs ...mergeLocation) []any {
		var s sampleData
		for _, loc := range locs {
			loc.appendTo(&s)
		}
		return []any{s.addresses, s.mappingStarts, s.mappingLimits, s.mappingOffsets, s.mappingFiles, s.mappingBuildIDs,
			s.lineNumbers, s.functionNames, s.functionSystemNames, s.functionFilenames, s.functionStartLines,
			value, "", int64(time.Second), period}
	}

	for _, tc := range []struct {
		name   string
		invert bool
		extra  []any
		ids    []uint64
	}{
		{"leaf first", false, nil, []uint64{1, 3, 1}},
		{"root first", true, nil, []uint64{1, 3, 1}},
		{"retry missing ID", false, nil, []uint64{1, 99, 1}},
		{"retry hash collision", false, locationRow(1, variant), []uint64{1, 3, 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn := &locationMergeConn{
				compact: [][]any{{tc.ids, int64(5), int64(1)}, {[]uint64{2, 4, 3}, int64(11), int64(2)}, {[]uint64{}, int64(3), int64(1)}},
				table:   [][]any{locationRow(3, native), locationRow(1, stored), locationRow(2, variant), locationRow(4, unresolved)},
				legacy:  [][]any{stackRow(5, 1, stored, native, stored), stackRow(11, 2, variant, unresolved, native), stackRow(3, 1)},
			}
			if tc.extra != nil {
				conn.table = append(conn.table, tc.extra)
			}
			merge := func(compact bool) []byte {
				q := NewQuerier(&Client{conn: conn}, log.NewNopLogger(), noop.NewTracerProvider().Tracer("test"),
					mem, mergeLocationSymbolizer{}, WithMergeLocationIDs(compact))
				p, err := q.QueryMerge(ctx, `cpu:samples:count:cpu:nanoseconds:delta{service="work"}`,
					time.Unix(0, 100), time.Unix(0, 106), []string{"service"}, tc.invert, "")
				require.NoError(t, err)
				require.Len(t, p.Samples, 1)
				defer p.Samples[0].Release()
				out, err := p.Samples[0].MarshalJSON()
				require.NoError(t, err)
				return out
			}

			want := merge(false)
			got := merge(true)
			require.JSONEq(t, string(want), string(got))
			require.Contains(t, string(got), base64.StdEncoding.EncodeToString([]byte("inlined")))
			require.True(t, strings.Contains(conn.queries[1], "GROUP BY location_ids, period, CAST(labels.service AS String)") ||
				strings.Contains(conn.queries[2], "GROUP BY location_ids, period, CAST(labels.service AS String)"))
			require.True(t, strings.Contains(conn.queries[1], "ARRAY JOIN arrayZip") ||
				strings.Contains(conn.queries[2], "ARRAY JOIN arrayZip"))
			if strings.HasPrefix(tc.name, "retry") {
				require.Len(t, conn.queries, 4)
				require.Equal(t, conn.queries[0], conn.queries[3])
			} else {
				require.Len(t, conn.queries, 3)
			}
		})
	}
}

func TestCompactMergeOverlapsQueriesAndCancelsOnFailure(t *testing.T) {
	for _, failingQuery := range []string{"stacks", "locations"} {
		t.Run(failingQuery, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			started := make(chan struct{})
			wantErr := errors.New("query failed")

			conn := &locationMergeConn{
				beforeQuery: func(ctx context.Context, query string, _ []any) error {
					locations := strings.Contains(query, "ARRAY JOIN arrayZip")
					if locations == (failingQuery == "locations") {
						select {
						case <-started:
							return wantErr
						case <-ctx.Done():
							return ctx.Err()
						}
					}
					close(started)
					<-ctx.Done()
					return ctx.Err()
				},
			}
			mem := memory.NewCheckedAllocator(memory.NewGoAllocator())
			defer mem.AssertSize(t, 0)
			q := NewQuerier(&Client{conn: conn}, log.NewNopLogger(), noop.NewTracerProvider().Tracer("test"),
				mem, nil, WithMergeLocationIDs(true))

			p, err := q.QueryMerge(ctx, "cpu:samples:count:cpu:nanoseconds:delta",
				time.Unix(0, 100), time.Unix(0, 106), nil, false, "")
			require.ErrorIs(t, err, wantErr)
			require.Empty(t, p.Samples)
			require.Len(t, conn.queries, 2)
		})
	}
}
