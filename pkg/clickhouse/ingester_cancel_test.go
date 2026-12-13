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
	"testing"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/go-kit/log"
)

// TestIngestCancelledContextSkipsClickHouse checks that a cancelled request returns its context error before it
// takes a ClickHouse connection; the ingester has no client here, so reaching PrepareBatch would panic.
func TestIngestCancelledContextSkipsClickHouse(t *testing.T) {
	schema := arrow.NewSchema([]arrow.Field{{Name: "value", Type: arrow.PrimitiveTypes.Int64}}, nil)
	b := array.NewRecordBuilder(memory.NewGoAllocator(), schema)
	defer b.Release()
	b.Field(0).(*array.Int64Builder).Append(1)
	record := b.NewRecordBatch()
	defer record.Release()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := NewIngester(log.NewNopLogger(), nil).Ingest(ctx, record)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Ingest() error = %v, want %v", err, context.Canceled)
	}
}
