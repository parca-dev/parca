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
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/trace/noop"
)

var errQueryRecorded = errors.New("query recorded")

// recordingConn records the statement of every query and fails it, so a querier method returns right after sending
// its statement.
type recordingConn struct {
	driver.Conn
	statements []string
}

func (c *recordingConn) Query(_ context.Context, query string, args ...any) (driver.Rows, error) {
	// Inline the arguments so the test checks which value each placeholder gets.
	var b strings.Builder
	parts := strings.Split(query, "?")
	for i, part := range parts {
		b.WriteString(part)
		if i < len(args) && i < len(parts)-1 {
			fmt.Fprint(&b, args[i])
		}
	}
	c.statements = append(c.statements, strings.Join(strings.Fields(b.String()), " "))
	return nil, errQueryRecorded
}

func TestTimeRangeQueriesBoundTimestamp(t *testing.T) {
	ctx := context.Background()
	conn := &recordingConn{}
	q := &Querier{
		client: &Client{conn: conn, cfg: Config{Database: "parca", Table: "stacktraces"}},
		tracer: noop.NewTracerProvider().Tracer(""),
	}

	// Both bounds fall inside a millisecond, so the timestamp bounds must round them toward zero.
	start := time.Unix(1700000000, 123456789)
	end := start.Add(10*time.Minute + 999999)
	const query = "parca_agent:samples:count:cpu:nanoseconds:delta{}"

	_, err := q.Labels(ctx, nil, start, end, "")
	require.ErrorIs(t, err, errQueryRecorded)
	_, err = q.Values(ctx, "pod", nil, start, end, "")
	require.ErrorIs(t, err, errQueryRecorded)
	_, err = q.ProfileTypes(ctx, start, end)
	require.ErrorIs(t, err, errQueryRecorded)
	_, err = q.QueryRange(ctx, query, start, end, time.Minute, 0, nil)
	require.ErrorIs(t, err, errQueryRecorded)
	_, err = q.QueryMerge(ctx, query, start, end, nil, false, "")
	require.ErrorIs(t, err, errQueryRecorded)
	_, err = q.GetProfileMetadataMappings(ctx, query, start, end)
	require.ErrorIs(t, err, errQueryRecorded)
	_, err = q.GetProfileMetadataLabels(ctx, query, start, end)
	require.ErrorIs(t, err, errQueryRecorded)

	require.Len(t, conn.statements, 7)
	for i, statement := range conn.statements {
		require.Contains(t, statement, "timestamp >= 1700000000123 AND timestamp <= 1700000600124", "statement %d: %s", i, statement)
		require.Regexp(t, `time_nanos >=? 1700000000123456789 AND time_nanos <=? 1700000600124456788`, statement, "statement %d", i)
	}
}
