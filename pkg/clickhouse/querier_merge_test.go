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
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/go-kit/log"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/trace/noop"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/parca-dev/parca/gen/proto/go/parca/query/v1alpha1"
	"github.com/parca-dev/parca/pkg/kv"
	"github.com/parca-dev/parca/pkg/parcacol"
	"github.com/parca-dev/parca/pkg/query"
)

// mergeConn answers every query with the same sample rows and totals row, and records each statement with its
// arguments inlined.
type mergeConn struct {
	driver.Conn
	samples    []sampleData
	totals     *sampleData
	statements []string
}

func (c *mergeConn) Query(_ context.Context, query string, args ...any) (driver.Rows, error) {
	var b strings.Builder
	parts := strings.Split(query, "?")
	for i, part := range parts {
		b.WriteString(part)
		if i < len(args) && i < len(parts)-1 {
			fmt.Fprint(&b, args[i])
		}
	}
	c.statements = append(c.statements, strings.Join(strings.Fields(b.String()), " "))
	return &sampleRows{samples: c.samples, totals: c.totals, next: -1}, nil
}

// sampleRows returns samples, then totals from Totals; a nil totals makes Totals fail, as for a query without
// WITH TOTALS.
type sampleRows struct {
	driver.Rows
	samples []sampleData
	totals  *sampleData
	next    int
}

func (r *sampleRows) Next() bool {
	r.next++
	return r.next < len(r.samples)
}

func (r *sampleRows) Scan(dest ...any) error {
	s := r.samples[r.next]
	return copyDest(dest, s.scanDest())
}

func (r *sampleRows) Totals(dest ...any) error {
	if r.totals == nil {
		return errors.New("no totals")
	}
	return copyDest(dest, r.totals.scanDest())
}

func (r *sampleRows) Err() error   { return nil }
func (r *sampleRows) Close() error { return nil }

func copyDest(dest, src []any) error {
	if len(dest) != len(src) {
		return fmt.Errorf("scan %d columns into %d destinations", len(src), len(dest))
	}
	for i := range dest {
		reflect.ValueOf(dest[i]).Elem().Set(reflect.ValueOf(src[i]).Elem())
	}
	return nil
}

// stack returns a sample whose frames have only an address, so the querier neither symbolizes nor decodes lines.
func stack(value int64, addresses ...uint64) sampleData {
	s := sampleData{value: value, duration: int64(time.Minute), period: 52631578}
	for _, a := range addresses {
		s.addresses = append(s.addresses, a)
		s.mappingStarts = append(s.mappingStarts, 0)
		s.mappingLimits = append(s.mappingLimits, 0)
		s.mappingOffsets = append(s.mappingOffsets, 0)
		s.mappingFiles = append(s.mappingFiles, "")
		s.mappingBuildIDs = append(s.mappingBuildIDs, "")
		s.lineNumbers = append(s.lineNumbers, 0)
		s.functionNames = append(s.functionNames, "")
		s.functionSystemNames = append(s.functionSystemNames, "")
		s.functionFilenames = append(s.functionFilenames, "")
		s.functionStartLines = append(s.functionStartLines, 0)
	}
	return s
}

func TestQueryMergeMinStackFraction(t *testing.T) {
	ctx := context.Background()
	tracer := noop.NewTracerProvider().Tracer("")
	start := time.Unix(1700000000, 0)
	end := start.Add(10 * time.Minute)
	const profileQuery = `parca_agent:samples:count:cpu:nanoseconds:delta{pod="a"}`

	// The two stacks ClickHouse returns hold 80 of the 100 in the totals row; HAVING dropped the other 20.
	samples := []sampleData{
		stack(50, 0x1100, 0x1000),
		stack(30, 0x1200, 0x1000),
	}
	totals := sampleData{value: 100, duration: int64(time.Minute)}

	newAPI := func(t *testing.T, conn *mergeConn, opts ...QuerierOption) (*Querier, *query.ColumnQueryAPI) {
		mem := memory.DefaultAllocator
		q := NewQuerier(
			&Client{conn: conn, cfg: Config{Database: "parca", Table: "stacktraces"}},
			log.NewNopLogger(), tracer, mem, nil, opts...,
		)
		api := query.NewColumnQueryAPI(
			log.NewNopLogger(), tracer, nil, q, mem,
			parcacol.NewArrowToProfileConverter(tracer, kv.NewKeyMaker()), nil,
		)
		return q, api
	}

	reportTotals := func(t *testing.T, api *query.ColumnQueryAPI) map[pb.QueryRequest_ReportType]int64 {
		res := map[pb.QueryRequest_ReportType]int64{}
		for _, reportType := range []pb.QueryRequest_ReportType{
			pb.QueryRequest_REPORT_TYPE_FLAMEGRAPH_ARROW,
			pb.QueryRequest_REPORT_TYPE_TOP,
			pb.QueryRequest_REPORT_TYPE_TABLE_ARROW,
			pb.QueryRequest_REPORT_TYPE_CALLGRAPH,
		} {
			resp, err := api.Query(ctx, &pb.QueryRequest{
				Mode: pb.QueryRequest_MODE_MERGE,
				Options: &pb.QueryRequest_Merge{Merge: &pb.MergeProfile{
					Query: profileQuery,
					Start: timestamppb.New(start),
					End:   timestamppb.New(end),
				}},
				ReportType: reportType,
			})
			require.NoError(t, err, reportType.String())
			res[reportType] = resp.Total
		}
		return res
	}

	t.Run("zero keeps every stack", func(t *testing.T) {
		conn := &mergeConn{samples: samples}
		q, api := newAPI(t, conn)

		p, err := q.QueryMerge(ctx, profileQuery, start, end, nil, false, "")
		require.NoError(t, err)
		defer p.Samples[0].Release()
		require.Equal(t, int64(2), p.Samples[0].NumRows())

		for reportType, total := range reportTotals(t, api) {
			require.Equal(t, int64(80), total, reportType.String())
		}
		for _, statement := range conn.statements {
			require.NotContains(t, statement, "HAVING")
			require.NotContains(t, statement, "TOTALS")
		}
	})

	t.Run("fraction drops stacks and keeps the total", func(t *testing.T) {
		conn := &mergeConn{samples: samples, totals: &totals}
		q, api := newAPI(t, conn, WithMergeMinStackFraction(0.01))

		p, err := q.QueryMerge(ctx, profileQuery, start, end, nil, false, "")
		require.NoError(t, err)
		defer p.Samples[0].Release()
		require.Equal(t, int64(3), p.Samples[0].NumRows())
		values := p.Samples[0].Column(p.Samples[0].Schema().FieldIndices("value")[0])
		require.Equal(t, "[50 30 20]", fmt.Sprint(values))

		// Every report counts the dropped value in its total, without attributing it to a function.
		for reportType, total := range reportTotals(t, api) {
			require.Equal(t, int64(100), total, reportType.String())
		}

		// The threshold sums the same rows the merge reads: same table, same filter, same arguments.
		require.Len(t, conn.statements, 5)
		for _, statement := range conn.statements {
			m := regexp.MustCompile(
				`FROM parca\.stacktraces WHERE (.+) GROUP BY .* WITH TOTALS ` +
					`HAVING value_sum >= 0\.01 \* \(SELECT sum\(value\) FROM parca\.stacktraces WHERE (.+)\) ` +
					`SETTINGS totals_mode = 'before_having'$`,
			).FindStringSubmatch(statement)
			require.NotNil(t, m, statement)
			require.Equal(t, m[1], m[2])
			require.Contains(t, m[1], "time_nanos >= 1700000000000000000 AND time_nanos <= 1700000600000000000")
			require.Contains(t, m[1], "labels.pod = a")
		}
	})

	t.Run("no residual when nothing was dropped", func(t *testing.T) {
		conn := &mergeConn{samples: samples, totals: &sampleData{value: 80}}
		q, _ := newAPI(t, conn, WithMergeMinStackFraction(0.01))

		p, err := q.QueryMerge(ctx, profileQuery, start, end, nil, false, "")
		require.NoError(t, err)
		defer p.Samples[0].Release()
		require.Equal(t, int64(2), p.Samples[0].NumRows())
	})

	t.Run("missing totals row fails the query", func(t *testing.T) {
		conn := &mergeConn{samples: samples}
		q, _ := newAPI(t, conn, WithMergeMinStackFraction(0.01))

		_, err := q.QueryMerge(ctx, profileQuery, start, end, nil, false, "")
		require.ErrorContains(t, err, "failed to scan totals")
	})
}
