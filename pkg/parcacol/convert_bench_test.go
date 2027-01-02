// Copyright 2022-2026 The Parca Authors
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
	"fmt"
	"testing"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"go.opentelemetry.io/otel/trace/noop"

	"github.com/parca-dev/parca/pkg/kv"
	"github.com/parca-dev/parca/pkg/profile"
)

func BenchmarkConvertLargeMerge(b *testing.B) {
	const samples = 440_000
	const depth = 104
	const locations = 100_000

	names := make([][]byte, 12_000)
	systemNames := make([][]byte, len(names))
	files := make([][]byte, 64)
	buildIDs := make([][]byte, len(files))
	for i := range names {
		names[i] = fmt.Appendf(nil, "module::worker::process_sample_%d", i)
		systemNames[i] = fmt.Appendf(nil, "_ZN6module6worker17process_sample_%dEv", i)
	}
	for i := range files {
		files[i] = fmt.Appendf(nil, "/usr/lib/application/module_%d.so", i)
		buildIDs[i] = fmt.Appendf(nil, "%040x", i)
	}

	makeBatch := func(first, end int) arrow.RecordBatch {
		w := profile.NewWriter(memory.DefaultAllocator, nil)
		defer w.Release()
		w.RecordBuilder.Reserve(end - first)
		w.Locations.Reserve((end - first) * depth)
		w.Line.Reserve((end - first) * depth)
		appendString := func(column *array.BinaryDictionaryBuilder, value []byte) {
			if err := column.Append(value); err != nil {
				b.Fatal(err)
			}
		}
		appendLine := func(function int, line int64) {
			w.Line.Append(true)
			w.LineNumber.Append(line)
			w.ColumnNumber.AppendNull()
			appendString(w.FunctionName, names[function])
			appendString(w.FunctionSystemName, systemNames[function])
			appendString(w.FunctionFilename, files[function%len(files)])
			w.FunctionStartLine.Append(int64(function % 100))
		}
		for i := first; i < end; i++ {
			w.LocationsList.Append(true)
			for frame := 0; frame < depth; frame++ {
				index := (i + frame*997) % locations
				if frame == depth-1 {
					index = (index + i/locations) % locations
				}
				function := index % len(names)
				w.Locations.Append(true)
				if index%5 == 0 {
					w.Addresses.Append(0)
					w.MappingStart.AppendNull()
					w.MappingLimit.AppendNull()
					w.MappingOffset.AppendNull()
					w.MappingFile.AppendNull()
					w.MappingBuildID.AppendNull()
				} else {
					mapping := index % len(files)
					start := uint64(mapping+1) << 24
					w.Addresses.Append(start + uint64(index))
					w.MappingStart.Append(start)
					w.MappingLimit.Append(start + 1<<24)
					w.MappingOffset.Append(0)
					appendString(w.MappingFile, files[mapping])
					appendString(w.MappingBuildID, buildIDs[mapping])
				}
				w.Lines.Append(true)
				appendLine(function, int64(index+100))
				if index%97 == 0 {
					appendLine((function+1)%len(names), int64(index+110))
				}
			}
			w.Value.Append(1)
			w.Diff.Append(0)
			w.TimeNanos.Append(0)
			w.Period.Append(1)
		}
		return w.RecordBuilder.NewRecordBatch()
	}
	p := profile.Profile{Samples: []arrow.RecordBatch{makeBatch(0, samples/2), makeBatch(samples/2, samples)}}
	defer p.Samples[0].Release()
	defer p.Samples[1].Release()

	c := NewArrowToProfileConverter(noop.NewTracerProvider().Tracer("bench"), kv.NewKeyMaker())
	b.ReportAllocs()
	for b.Loop() {
		result, err := c.Convert(b.Context(), p)
		if err != nil {
			b.Fatal(err)
		}
		if len(result.Samples) != samples {
			b.Fatalf("converted %d samples, want %d", len(result.Samples), samples)
		}
	}
}
