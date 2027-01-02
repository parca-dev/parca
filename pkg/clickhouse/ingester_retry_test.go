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
	"cmp"
	"context"
	sqldriver "database/sql/driver"
	"fmt"
	"io"
	"net"
	"os"
	"syscall"
	"testing"
	"time"

	ch "github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/go-kit/log"
	"github.com/go-kit/log/level"
	"github.com/stretchr/testify/require"

	"github.com/parca-dev/parca/pkg/profile"
)

func TestIngestRetriesOnlyBeforeRowsMayHaveBeenAccepted(t *testing.T) {
	reset := fmt.Errorf("read first block: %w", &net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET})
	shutdown := &ch.Exception{Code: 236}
	unknownTable := &ch.Exception{Code: 60}
	badConn := fmt.Errorf("send: %w", sqldriver.ErrBadConn)
	for _, tc := range []struct {
		name                string
		prepareErr, sendErr error
		cancelDuringPrepare bool
		deadlineExpired     bool
		failBothAttempts    bool
		wantErr             error
		wantAttempts        int
		wantRows            []int64
		wantRetryStage      string
	}{
		{name: "broken connection during prepare", prepareErr: reset, wantAttempts: 2, wantRows: []int64{42}, wantRetryStage: "prepare"},
		{name: "EOF during prepare", prepareErr: io.EOF, wantAttempts: 2, wantRows: []int64{42}, wantRetryStage: "prepare"},
		{name: "shutdown during prepare", prepareErr: shutdown, wantAttempts: 2, wantRows: []int64{42}, wantRetryStage: "prepare"},
		{name: "server network error during prepare", prepareErr: &ch.Exception{Code: 210}, wantAttempts: 2, wantRows: []int64{42}, wantRetryStage: "prepare"},
		{name: "non-transient server exception", prepareErr: unknownTable, wantErr: unknownTable, wantAttempts: 1},
		{name: "bad connection during first send", sendErr: badConn, wantAttempts: 2, wantRows: []int64{42}, wantRetryStage: "first_send"},
		{name: "lost acknowledgment", sendErr: io.EOF, wantErr: io.EOF, wantAttempts: 1, wantRows: []int64{42}},
		{name: "shutdown after rows were sent", sendErr: shutdown, wantErr: shutdown, wantAttempts: 1, wantRows: []int64{42}},
		{name: "canceled while preparing", prepareErr: reset, cancelDuringPrepare: true, wantErr: context.Canceled, wantAttempts: 1},
		{name: "driver reports deadline", prepareErr: &net.OpError{Op: "read", Err: context.DeadlineExceeded}, wantErr: context.DeadlineExceeded, wantAttempts: 1},
		{name: "driver socket timeout", prepareErr: os.ErrDeadlineExceeded, wantErr: os.ErrDeadlineExceeded, wantAttempts: 1},
		{name: "deadline expired before preparing", deadlineExpired: true, wantErr: context.DeadlineExceeded},
		{name: "second connection also broken", prepareErr: reset, failBothAttempts: true, wantErr: reset, wantAttempts: 2, wantRetryStage: "prepare"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tc.deadlineExpired {
				expired, cancelDeadline := context.WithDeadline(ctx, time.Now().Add(-time.Second))
				defer cancelDeadline()
				ctx = expired
			}

			var inserted []int64
			attempts := 0
			conn := retryTestConn{prepare: func() (driver.Batch, error) {
				attempts++
				if tc.cancelDuringPrepare {
					cancel()
				}
				if attempts == 1 || tc.failBothAttempts {
					if tc.prepareErr != nil {
						return nil, tc.prepareErr
					}
					return &retryTestBatch{inserted: &inserted, sendErr: tc.sendErr, acceptsRows: tc.sendErr != badConn}, nil
				}
				return &retryTestBatch{inserted: &inserted, acceptsRows: true}, nil
			}}
			builder := array.NewRecordBuilder(memory.DefaultAllocator, arrow.NewSchema([]arrow.Field{
				{Name: profile.ColumnValue, Type: arrow.PrimitiveTypes.Int64},
			}, nil))
			defer builder.Release()
			builder.Field(0).(*array.Int64Builder).Append(42)
			record := builder.NewRecordBatch()
			defer record.Release()

			var entries [][]any
			logger := log.LoggerFunc(func(keyvals ...any) error {
				entries = append(entries, keyvals)
				return nil
			})
			ingester := NewIngester(logger, &Client{conn: conn})
			require.ErrorIs(t, ingester.Ingest(ctx, record), tc.wantErr)
			require.Equal(t, tc.wantAttempts, attempts)
			require.Equal(t, tc.wantRows, inserted)
			if tc.wantRetryStage == "" {
				require.Empty(t, entries)
				return
			}

			require.Len(t, entries, 1)
			require.Len(t, entries[0], 10)
			require.Equal(t, []any{
				"level", level.WarnValue(),
				"msg", "retrying ClickHouse insert",
				"stage", tc.wantRetryStage,
				"attempt", 2,
				"err",
			}, entries[0][:9])
			require.ErrorIs(t, entries[0][9].(error), cmp.Or(tc.prepareErr, tc.sendErr))
		})
	}
}

type retryTestConn struct {
	driver.Conn
	prepare func() (driver.Batch, error)
}

func (c retryTestConn) PrepareBatch(context.Context, string, ...driver.PrepareBatchOption) (driver.Batch, error) {
	return c.prepare()
}

type retryTestBatch struct {
	driver.Batch
	rows        []int64
	inserted    *[]int64
	sendErr     error
	acceptsRows bool
}

func (b *retryTestBatch) Append(values ...any) error {
	b.rows = append(b.rows, values[9].(int64))
	return nil
}

func (b *retryTestBatch) Send() error {
	if b.acceptsRows {
		*b.inserted = append(*b.inserted, b.rows...)
	}
	return b.sendErr
}

func (b *retryTestBatch) Abort() error { return nil }
