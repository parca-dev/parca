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
	"crypto/tls"
	"fmt"
	"sync"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
)

// Config holds ClickHouse connection configuration.
type Config struct {
	// MaxOpenConns caps the open connections that inserts and queries share; zero keeps the driver's default.
	MaxOpenConns int
	// DialTimeout bounds both opening a connection and waiting for a free one; zero keeps the driver's default.
	DialTimeout time.Duration
	// MaxConcurrentInserts caps the batches being prepared and sent at once, so a burst of uploads cannot take every
	// connection and starve queries; zero means no limit.
	MaxConcurrentInserts int

	Address  string
	Database string
	Username string
	Password string
	Table    string
	Secure   bool
}

// Client is a wrapper around the ClickHouse connection.
type Client struct {
	conn driver.Conn
	cfg  Config
	// inserts holds one slot per batch in progress when MaxConcurrentInserts is set.
	inserts chan struct{}
}

// NewClient creates a new ClickHouse client with the given configuration.
// It first connects without a database to ensure the database can be created,
// then reconnects with the database specified.
func NewClient(ctx context.Context, cfg Config) (*Client, error) {
	// First, connect without specifying a database to allow database creation
	opts := &clickhouse.Options{
		Addr: []string{cfg.Address},
		Auth: clickhouse.Auth{
			Username: cfg.Username,
			Password: cfg.Password,
		},
	}
	opts.MaxOpenConns = cfg.MaxOpenConns
	opts.DialTimeout = cfg.DialTimeout

	if cfg.Secure {
		opts.TLS = &tls.Config{}
	}

	conn, err := clickhouse.Open(opts)
	if err != nil {
		return nil, fmt.Errorf("failed to open ClickHouse connection: %w", err)
	}

	// Create database if it doesn't exist
	if err := conn.Exec(ctx, fmt.Sprintf("CREATE DATABASE IF NOT EXISTS %s", cfg.Database)); err != nil {
		conn.Close()
		return nil, fmt.Errorf("failed to create database: %w", err)
	}

	// Close the initial connection
	conn.Close()

	// Now connect with the database specified
	opts.Auth.Database = cfg.Database
	conn, err = clickhouse.Open(opts)
	if err != nil {
		return nil, fmt.Errorf("failed to open ClickHouse connection with database: %w", err)
	}

	c := &Client{
		conn: conn,
		cfg:  cfg,
	}
	if cfg.MaxConcurrentInserts > 0 {
		c.inserts = make(chan struct{}, cfg.MaxConcurrentInserts)
	}
	return c, nil
}

// Close closes the ClickHouse connection.
func (c *Client) Close() error {
	return c.conn.Close()
}

// Conn returns the underlying ClickHouse connection.
func (c *Client) Conn() driver.Conn {
	return c.conn
}

// Config returns the client configuration.
func (c *Client) Config() Config {
	return c.cfg
}

// Database returns the database name.
func (c *Client) Database() string {
	return c.cfg.Database
}

// Table returns the table name.
func (c *Client) Table() string {
	return c.cfg.Table
}

// FullTableName returns the fully qualified table name (database.table).
func (c *Client) FullTableName() string {
	return fmt.Sprintf("%s.%s", c.cfg.Database, c.cfg.Table)
}

// EnsureSchema creates the table if it doesn't exist.
// Note: The database is already created in NewClient.
func (c *Client) EnsureSchema(ctx context.Context) error {
	// Create table using the schema definition
	schema := CreateTableSQL(c.cfg.Database, c.cfg.Table)
	if err := c.conn.Exec(ctx, schema); err != nil {
		return fmt.Errorf("failed to create table: %w", err)
	}

	return nil
}

// Query executes a query and returns the rows.
func (c *Client) Query(ctx context.Context, query string, args ...interface{}) (driver.Rows, error) {
	return c.conn.Query(ctx, query, args...)
}

// Exec executes a query without returning rows.
func (c *Client) Exec(ctx context.Context, query string, args ...interface{}) error {
	return c.conn.Exec(ctx, query, args...)
}

// PrepareBatch prepares a batch for insertion. With MaxConcurrentInserts set, it first waits for an insert slot,
// which the batch gives back when it is sent, aborted, closed, or fails to append a row.
func (c *Client) PrepareBatch(ctx context.Context, query string) (driver.Batch, error) {
	if c.inserts == nil {
		return c.conn.PrepareBatch(ctx, query)
	}

	select {
	case c.inserts <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	release := sync.OnceFunc(func() { <-c.inserts })

	batch, err := c.conn.PrepareBatch(ctx, query)
	if err != nil {
		release()
		return nil, err
	}
	return &limitedBatch{Batch: batch, release: release}, nil
}

// limitedBatch gives back its insert slot whenever the driver releases the batch's connection.
type limitedBatch struct {
	driver.Batch
	release func()
}

func (b *limitedBatch) Append(v ...any) error {
	err := b.Batch.Append(v...)
	if err != nil {
		b.release()
	}
	return err
}

func (b *limitedBatch) Send() error {
	defer b.release()
	return b.Batch.Send()
}

func (b *limitedBatch) Abort() error {
	defer b.release()
	return b.Batch.Abort()
}

func (b *limitedBatch) Close() error {
	defer b.release()
	return b.Batch.Close()
}
