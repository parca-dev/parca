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
	"context"
	"fmt"
	"math/rand"
	"testing"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/trace/noop"

	"github.com/parca-dev/parca/pkg/kv"
	"github.com/parca-dev/parca/pkg/profile"
)

type testLine struct {
	line                                int64
	name, systemName, filename          string
	startLine                           int64
	noFunctionName, noFunctionStartLine bool
}

type testFrame struct {
	address                   uint64
	start, limit, offset      uint64
	file, buildID             string
	lines                     []testLine
	nullLines, nullBuildIDStr bool
}

func writeSamples(t testing.TB, mem memory.Allocator, stacks [][]testFrame) arrow.RecordBatch {
	t.Helper()
	w := profile.NewWriter(mem, nil)
	defer w.Release()

	for i, stack := range stacks {
		w.LocationsList.Append(true)
		for _, f := range stack {
			w.Locations.Append(true)
			w.Addresses.Append(f.address)
			w.MappingStart.Append(f.start)
			w.MappingLimit.Append(f.limit)
			w.MappingOffset.Append(f.offset)
			require.NoError(t, w.MappingFile.Append([]byte(f.file)))
			if f.nullBuildIDStr {
				w.MappingBuildID.AppendNull()
			} else {
				require.NoError(t, w.MappingBuildID.Append([]byte(f.buildID)))
			}
			if f.nullLines {
				w.Lines.AppendNull()
				continue
			}
			w.Lines.Append(true)
			for _, l := range f.lines {
				w.Line.Append(true)
				w.LineNumber.Append(l.line)
				w.ColumnNumber.Append(0)
				if l.noFunctionName {
					w.FunctionName.AppendNull()
				} else {
					require.NoError(t, w.FunctionName.Append([]byte(l.name)))
				}
				require.NoError(t, w.FunctionSystemName.Append([]byte(l.systemName)))
				require.NoError(t, w.FunctionFilename.Append([]byte(l.filename)))
				if l.noFunctionStartLine {
					w.FunctionStartLine.AppendNull()
				} else {
					w.FunctionStartLine.Append(l.startLine)
				}
			}
		}
		w.Value.Append(int64(i + 1))
		w.Diff.Append(0)
		w.TimeNanos.Append(0)
		w.Period.Append(1)
	}

	return w.RecordBuilder.NewRecordBatch()
}

// requireUncachedIDs checks every ID against a fresh KeyMaker called on the
// same values, which is what Convert did before it cached IDs.
func requireUncachedIDs(t testing.TB, p profile.OldProfile) {
	t.Helper()
	key := kv.NewKeyMaker()
	for _, s := range p.Samples {
		for _, loc := range s.Locations {
			if loc.Mapping != nil {
				require.Equal(t, key.MakeMappingID(loc.Mapping), loc.Mapping.Id)
			}
			for _, l := range loc.Lines {
				if l.Function != nil {
					require.Equal(t, key.MakeFunctionID(l.Function), l.Function.Id)
				}
			}
			require.Equal(t, key.MakeProfileLocationID(loc), loc.ID)
		}
	}
}

func TestConvertCachedIDsMatchKeyMaker(t *testing.T) {
	native := func(addr uint64, buildID string, start, limit uint64, fn string) testFrame {
		return testFrame{
			address: addr, start: start, limit: limit, offset: 0x1000,
			file: "/usr/lib/libfoo.so", buildID: buildID,
			lines: []testLine{{line: 10, name: fn, filename: "foo.c", startLine: 5}},
		}
	}
	interpreted := func(lines ...testLine) testFrame {
		return testFrame{lines: lines}
	}

	stacks := [][]testFrame{
		{
			native(0x10, "a", 0x1000, 0x2000, "f"),
			// Same address, other mapping.
			native(0x10, "b", 0x1000, 0x2000, "f"),
			// Other mapping inputs that round to the same mapping ID.
			native(0x10, "a", 0x1000, 0x1fff, "f"),
			// No mapping and no lines.
			{address: 0x10, nullLines: true, nullBuildIDStr: true},
			// Address 0: the lines take part in the location ID.
			interpreted(testLine{line: 1, name: "g", filename: "a.py"}),
			interpreted(testLine{line: 2, name: "g", filename: "a.py"}),
			interpreted(testLine{line: 1, name: "h", filename: "a.py"}),
			interpreted(testLine{line: 1, name: "g", filename: "a.py"}, testLine{line: 3, name: "i", filename: "a.py"}),
			// A line without a function.
			interpreted(testLine{line: 1, noFunctionName: true, noFunctionStartLine: true}),
			// Function inputs that differ in one field each.
			interpreted(testLine{line: 1, name: "g", filename: "a.py", startLine: 1}),
			interpreted(testLine{line: 1, name: "g", systemName: "g", filename: "a.py"}),
			interpreted(testLine{line: 1, name: "g"}),
			interpreted(testLine{line: 1, name: "ga", filename: ".py"}),
		},
	}
	// Repeat every frame in another order and in a second record so that
	// cache hits happen across samples and records.
	reversed := make([]testFrame, len(stacks[0]))
	for i, f := range stacks[0] {
		reversed[len(reversed)-1-i] = f
	}
	stacks = append(stacks, reversed, stacks[0])

	mem := memory.NewCheckedAllocator(memory.DefaultAllocator)
	defer mem.AssertSize(t, 0)
	r1 := writeSamples(t, mem, stacks)
	defer r1.Release()
	r2 := writeSamples(t, mem, stacks[:2])
	defer r2.Release()

	c := NewArrowToProfileConverter(noop.NewTracerProvider().Tracer(""), kv.NewKeyMaker())
	p, err := c.Convert(context.Background(), profile.Profile{Samples: []arrow.RecordBatch{r1, r2}})
	require.NoError(t, err)
	require.Len(t, p.Samples, 5)
	requireUncachedIDs(t, p)
}

// syntheticStacks returns n stacks of about 48 frames, of which about 40% are
// distinct; the rest repeat an earlier stack, as they do when a merge groups
// the same stack by more than one period or label. About 70% of frames are
// native frames with an address, the rest are interpreted frames at address 0.
func syntheticStacks(n int) [][]testFrame {
	rng := rand.New(rand.NewSource(1))
	const framePool = 6000
	frames := make([]testFrame, framePool)
	for i := range frames {
		fn := testLine{
			line:       int64(i % 900),
			name:       fmt.Sprintf("namespace::structured_kernel_impl_%d<c10::Half>::operator()", i),
			systemName: fmt.Sprintf("_ZN9namespace22structured_kernel_impl_%dEv", i),
			filename:   fmt.Sprintf("/src/kernels/kernels_%d.cpp", i%300),
			startLine:  int64(i % 500),
		}
		if i%10 < 7 {
			lib := uint64(i % 40)
			frames[i] = testFrame{
				address: 0x7f0000000000 + uint64(i)*4096,
				start:   0x7f0000000000 + lib*0x10000000,
				limit:   0x7f0000000000 + lib*0x10000000 + 0x8000000,
				file:    fmt.Sprintf("/usr/lib/python3.11/site-packages/torch/lib/libtorch_module_%d.so", lib),
				buildID: fmt.Sprintf("%040x", lib),
				lines:   []testLine{fn},
			}
		} else {
			fn.name = fmt.Sprintf("module_%d.function_%d", i%300, i)
			fn.systemName = fn.name
			fn.filename = fmt.Sprintf("/app/module_%d.py", i%300)
			frames[i] = testFrame{lines: []testLine{fn}}
		}
	}

	distinct := n * 4 / 10
	if distinct == 0 {
		distinct = 1
	}
	stacks := make([][]testFrame, n)
	for i := 0; i < distinct; i++ {
		depth := 38 + rng.Intn(21)
		s := make([]testFrame, depth)
		for j := range s {
			s[j] = frames[rng.Intn(framePool)]
		}
		stacks[i] = s
	}
	for i := distinct; i < n; i++ {
		stacks[i] = stacks[rng.Intn(distinct)]
	}
	return stacks
}

func TestConvertCachedIDsMatchKeyMakerSynthetic(t *testing.T) {
	mem := memory.NewCheckedAllocator(memory.DefaultAllocator)
	defer mem.AssertSize(t, 0)
	r := writeSamples(t, mem, syntheticStacks(500))
	defer r.Release()

	c := NewArrowToProfileConverter(noop.NewTracerProvider().Tracer(""), kv.NewKeyMaker())
	p, err := c.Convert(context.Background(), profile.Profile{Samples: []arrow.RecordBatch{r}})
	require.NoError(t, err)
	requireUncachedIDs(t, p)
}

func BenchmarkConvert(b *testing.B) {
	r := writeSamples(b, memory.DefaultAllocator, syntheticStacks(10000))
	defer r.Release()
	c := NewArrowToProfileConverter(noop.NewTracerProvider().Tracer(""), kv.NewKeyMaker())
	p := profile.Profile{Samples: []arrow.RecordBatch{r}}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := c.Convert(context.Background(), p); err != nil {
			b.Fatal(err)
		}
	}
}
