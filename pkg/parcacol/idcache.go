// Copyright 2026 The Parca Authors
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

package parcacol

import (
	"encoding/binary"

	pb "github.com/parca-dev/parca/gen/proto/go/parca/metastore/v1alpha1"
	"github.com/parca-dev/parca/pkg/kv"
	"github.com/parca-dev/parca/pkg/profile"
)

type functionKey struct {
	name       string
	systemName string
	filename   string
	startLine  int64
}

type mappingKey struct {
	start   uint64
	limit   uint64
	offset  uint64
	file    string
	buildID string
}

// idCache remembers the IDs that a KeyMaker returned during one conversion,
// keyed on every field the KeyMaker reads, so that each distinct function,
// mapping and location is hashed once instead of once per frame. It is not
// safe for concurrent use.
type idCache struct {
	key       *kv.KeyMaker
	functions map[functionKey]string
	mappings  map[mappingKey]string
	locations map[string]string
	buf       []byte
}

func newIDCache(key *kv.KeyMaker) *idCache {
	return &idCache{
		key:       key,
		functions: map[functionKey]string{},
		mappings:  map[mappingKey]string{},
		locations: map[string]string{},
	}
}

func (c *idCache) functionID(f *pb.Function) string {
	k := functionKey{name: f.Name, systemName: f.SystemName, filename: f.Filename, startLine: f.StartLine}
	if id, ok := c.functions[k]; ok {
		return id
	}
	id := c.key.MakeFunctionID(f)
	c.functions[k] = id
	return id
}

func (c *idCache) mappingID(m *pb.Mapping) string {
	k := mappingKey{start: m.Start, limit: m.Limit, offset: m.Offset, file: m.File, buildID: m.BuildId}
	if id, ok := c.mappings[k]; ok {
		return id
	}
	id := c.key.MakeMappingID(m)
	c.mappings[k] = id
	return id
}

// locationID encodes the fields MakeProfileLocationID reads: whether the
// location has a mapping, the mapping ID, the address and, only for address
// 0, the function ID and line number of every line. Strings are length
// prefixed so that different inputs never encode the same key.
func (c *idCache) locationID(l *profile.Location) string {
	b := c.buf[:0]
	if l.Mapping != nil {
		b = append(b, 1)
		b = appendString(b, l.Mapping.Id)
	} else {
		b = append(b, 0)
	}
	b = binary.BigEndian.AppendUint64(b, l.Address)
	if l.Address == 0 {
		for _, line := range l.Lines {
			if line.Function != nil {
				b = append(b, 1)
				b = appendString(b, line.Function.Id)
			} else {
				b = append(b, 0)
			}
			b = binary.BigEndian.AppendUint64(b, uint64(line.Line))
		}
	}
	c.buf = b

	if id, ok := c.locations[string(b)]; ok {
		return id
	}
	id := c.key.MakeProfileLocationID(l)
	c.locations[string(b)] = id
	return id
}

func appendString(b []byte, s string) []byte {
	b = binary.AppendUvarint(b, uint64(len(s)))
	return append(b, s...)
}
