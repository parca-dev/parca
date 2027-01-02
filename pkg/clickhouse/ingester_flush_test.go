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
	"strings"
	"testing"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/go-kit/log"

	"github.com/parca-dev/parca/pkg/profile"
)

// recordingBatch counts the rows appended since the last flush and records the size of every block it would send.
type recordingBatch struct {
	driver.Batch
	pending int
	blocks  []int
	sent    bool
}

func (b *recordingBatch) Append(...any) error { b.pending++; return nil }
func (b *recordingBatch) Abort() error        { return nil }

func (b *recordingBatch) Flush() error {
	if b.pending > 0 {
		b.blocks = append(b.blocks, b.pending)
	}
	b.pending = 0
	return nil
}

func (b *recordingBatch) Send() error {
	if err := b.Flush(); err != nil {
		return err
	}
	b.sent = true
	return nil
}

type batchConn struct {
	driver.Conn
	batch *recordingBatch
}

func (c batchConn) PrepareBatch(context.Context, string, ...driver.PrepareBatchOption) (driver.Batch, error) {
	return c.batch, nil
}

// TestIngestFlushesBoundedBlocks checks that a large record reaches ClickHouse as several blocks of bounded size
// rather than as one block, and that every row is still sent.
func TestIngestFlushesBoundedBlocks(t *testing.T) {
	schema := arrow.NewSchema([]arrow.Field{
		{Name: profile.ColumnName, Type: arrow.BinaryTypes.String},
		{Name: profile.ColumnValue, Type: arrow.PrimitiveTypes.Int64},
	}, nil)
	b := array.NewRecordBuilder(memory.NewGoAllocator(), schema)
	defer b.Release()
	name := strings.Repeat("n", 100)
	const rows = 10
	for i := 0; i < rows; i++ {
		b.Field(0).(*array.StringBuilder).Append(name)
		b.Field(1).(*array.Int64Builder).Append(int64(i))
	}
	record := b.NewRecordBatch()
	defer record.Release()

	batch := &recordingBatch{}
	ingester := NewIngester(log.NewNopLogger(), &Client{conn: batchConn{batch: batch}})
	// Each row is about 140 bytes (a 100-byte name plus five 8-byte numbers), so three rows pass the bound.
	ingester.flushBytes = 3 * 120

	if err := ingester.Ingest(context.Background(), record); err != nil {
		t.Fatalf("Ingest() error = %v", err)
	}
	if !batch.sent {
		t.Fatal("Ingest() did not send the batch")
	}
	want := []int{3, 3, 3, 1}
	if len(batch.blocks) != len(want) {
		t.Fatalf("blocks = %v, want %v", batch.blocks, want)
	}
	for i := range want {
		if batch.blocks[i] != want[i] {
			t.Fatalf("blocks = %v, want %v", batch.blocks, want)
		}
	}
}
