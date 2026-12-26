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
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// unreachableAddress refuses connections, so any statement the client sends fails.
const unreachableAddress = "127.0.0.1:1"

func TestSkipSchemaCreationSendsNoStatements(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	client, err := NewClient(ctx, Config{
		Address:            unreachableAddress,
		Database:           "parca",
		Table:              "stacktraces",
		SkipSchemaCreation: true,
	})
	require.NoError(t, err)
	defer client.Close()

	require.NoError(t, client.EnsureSchema(ctx))
}

func TestSchemaCreationSendsStatements(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	_, err := NewClient(ctx, Config{
		Address:  unreachableAddress,
		Database: "parca",
		Table:    "stacktraces",
	})
	require.ErrorContains(t, err, "failed to create database")
}
