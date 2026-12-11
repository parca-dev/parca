// Copyright 2023-2026 The Parca Authors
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

package cache

import (
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
)

func TestLRUCache(t *testing.T) {
	reg := prometheus.NewRegistry()
	c := NewLRUCache[string, int](reg, 2)

	c.Add("key1", 1)
	c.Add("key2", 2)

	v, ok := c.Get("key1")
	if !ok || v != 1 {
		t.Errorf("expected to get key1 = 1, got %v, %v", v, ok)
	}

	v, ok = c.Peek("key2")
	if !ok || v != 2 {
		t.Errorf("expected to peek key2 = 2, got %v, %v", v, ok)
	}

	c.Add("key3", 3)

	_, ok = c.Get("key2")
	if ok {
		t.Errorf("expected key1 to be evicted, but was still present")
	}

	c.Remove("key1")
	_, ok = c.Peek("key2")
	if ok {
		t.Errorf("expected key2 to be removed, but was still present")
	}
}

func TestLRUCacheWithTTL(t *testing.T) {
	reg := prometheus.NewRegistry()
	c := NewLRUCacheWithTTL[string, int](reg, 2, 1*time.Millisecond)

	c.Add("key1", 1)
	v, ok := c.Get("key1")
	if !ok || v != 1 {
		t.Errorf("expected value 1 for key1, got %v", v)
	}

	time.Sleep(2 * time.Millisecond)
	_, ok = c.Get("key1")
	if ok {
		t.Errorf("expected key1 to expire")
	}

	c.Add("key2", 2)
	v, ok = c.Peek("key2")
	if !ok || v != 2 {
		t.Errorf("expected value 2 for key2, got %v", v)
	}
	v, ok = c.Get("key2")
	if !ok || v != 2 {
		t.Errorf("expected value 2 for key2, got %v", v)
	}
	c.Add("key3", 3)

	v, ok = c.Peek("key2")
	if !ok || v != 2 {
		t.Errorf("expected value 2 for key2, got %v", v)
	}

	c.Remove("key2")
	_, ok = c.Get("key2")
	if ok {
		t.Errorf("expected key2 to be removed")
	}

	c.Add("key4", 4)
	c.Add("key5", 5)

	_, ok = c.Get("key3")
	if ok {
		t.Errorf("expected key3 to be evicted, but was still present")
	}
}

func TestLRUCacheWithEvictionTTL(t *testing.T) {
	evictedKeys := make([]string, 0)
	onEvictedFun := func(key string, value int) {
		evictedKeys = append(evictedKeys, key)
	}
	reg := prometheus.NewRegistry()
	c := NewLRUCacheWithEvictionTTL[string, int](reg, 2, 1*time.Millisecond, onEvictedFun)

	c.Add("key1", 1)
	v, ok := c.Get("key1")
	if !ok || v != 1 {
		t.Errorf("expected value 1 for key1, got %v", v)
	}

	time.Sleep(2 * time.Millisecond)
	_, ok = c.Get("key1")
	if ok {
		t.Errorf("expected key1 to expire")
	}
	require.Equal(t, []string{"key1"}, evictedKeys)

	c.Add("key2", 2)
	v, ok = c.Peek("key2")
	if !ok || v != 2 {
		t.Errorf("expected value 2 for key2, got %v", v)
	}
	v, ok = c.Get("key2")
	if !ok || v != 2 {
		t.Errorf("expected value 2 for key2, got %v", v)
	}
	c.Add("key3", 3)

	require.Equal(t, []string{"key1"}, evictedKeys)

	v, ok = c.Peek("key2")
	if !ok || v != 2 {
		t.Errorf("expected value 2 for key2, got %v", v)
	}

	require.Equal(t, []string{"key1"}, evictedKeys)

	c.Remove("key2")
	_, ok = c.Get("key2")
	if ok {
		t.Errorf("expected key2 to be removed")
	}

	require.Equal(t, []string{"key1", "key2"}, evictedKeys)

	c.Add("key4", 4)
	c.Add("key5", 5)

	require.Equal(t, []string{"key1", "key2", "key3"}, evictedKeys)

	_, ok = c.Get("key3")
	if ok {
		t.Errorf("expected key3 to be evicted, but was still present")
	}
}

// Get moves the entry to the front of the LRU list, so concurrent Gets must
// not share a read lock; a corrupted list panics on the next eviction.
func TestLRUCachesConcurrentGetAndAdd(t *testing.T) {
	type getAdder interface {
		Get(key int) (int, bool)
		Add(key, value int)
	}
	const size = 8
	withEviction, err := NewLRUWithEviction[int, int](prometheus.NewRegistry(), size, func(int, int) {})
	require.NoError(t, err)
	caches := map[string]getAdder{
		"LRUCache":                NewLRUCache[int, int](prometheus.NewRegistry(), size),
		"LRUWithEviction":         withEviction,
		"LRUCacheWithTTL":         NewLRUCacheWithTTL[int, int](prometheus.NewRegistry(), size, time.Hour),
		"LRUCacheWithEvictionTTL": NewLRUCacheWithEvictionTTL[int, int](prometheus.NewRegistry(), size, time.Hour, func(int, int) {}),
	}
	for name, c := range caches {
		t.Run(name, func(t *testing.T) {
			for i := 0; i < size; i++ {
				c.Add(i, i)
			}
			var wg sync.WaitGroup
			for g := 0; g < 8; g++ {
				wg.Add(1)
				go func(g int) {
					defer wg.Done()
					for i := 0; i < 20000; i++ {
						key := (g*31 + i) % (2 * size)
						if _, ok := c.Get(key); !ok {
							c.Add(key, i)
						}
					}
				}(g)
			}
			wg.Wait()
		})
	}
}
