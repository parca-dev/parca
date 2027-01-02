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
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
)

// fakeConn hands out fake batches; any other driver.Conn method panics through the nil embedded interface.
type fakeConn struct{ driver.Conn }

func (fakeConn) PrepareBatch(context.Context, string, ...driver.PrepareBatchOption) (driver.Batch, error) {
	return fakeBatch{}, nil
}

var errAppend = errors.New("append failed")

// fakeBatch fails Append with errAppend and succeeds at everything else.
type fakeBatch struct{ driver.Batch }

func (fakeBatch) Append(...any) error { return errAppend }
func (fakeBatch) Send() error         { return nil }
func (fakeBatch) Abort() error        { return nil }
func (fakeBatch) Close() error        { return nil }

func newLimitedClient(limit int) *Client {
	return &Client{conn: fakeConn{}, inserts: make(chan struct{}, limit)}
}

// waitTimesOut reports whether PrepareBatch blocks until a short deadline because every insert slot is taken.
func waitTimesOut(t *testing.T, c *Client) bool {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err := c.PrepareBatch(ctx, "INSERT INTO t")
	return errors.Is(err, context.DeadlineExceeded)
}

func TestPrepareBatchWaitsForAnInsertSlot(t *testing.T) {
	for name, finish := range map[string]func(driver.Batch){
		"send":           func(b driver.Batch) { _ = b.Send() },
		"abort":          func(b driver.Batch) { _ = b.Abort() },
		"close":          func(b driver.Batch) { _ = b.Close() },
		"append error":   func(b driver.Batch) { _ = b.Append(1) },
		"finished twice": func(b driver.Batch) { _ = b.Append(1); _ = b.Send() },
	} {
		t.Run(name, func(t *testing.T) {
			c := newLimitedClient(1)
			batch, err := c.PrepareBatch(context.Background(), "INSERT INTO t")
			if err != nil {
				t.Fatalf("PrepareBatch() error = %v", err)
			}
			if !waitTimesOut(t, c) {
				t.Fatal("second PrepareBatch() did not wait while the only slot was taken")
			}

			finish(batch)

			if waitTimesOut(t, c) {
				t.Fatal("PrepareBatch() still waits after the first batch finished")
			}
			if len(c.inserts) != 1 {
				t.Fatalf("slots in use = %d, want 1 (the batch just prepared)", len(c.inserts))
			}
		})
	}
}

func TestPrepareBatchWithoutLimitDoesNotWait(t *testing.T) {
	c := &Client{conn: fakeConn{}}
	for i := 0; i < 3; i++ {
		if _, err := c.PrepareBatch(context.Background(), "INSERT INTO t"); err != nil {
			t.Fatalf("PrepareBatch() error = %v", err)
		}
	}
}
