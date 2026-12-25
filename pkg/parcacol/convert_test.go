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
	"testing"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/stretchr/testify/require"

	pb "github.com/parca-dev/parca/gen/proto/go/parca/metastore/v1alpha1"
	"github.com/parca-dev/parca/pkg/kv"
	"github.com/parca-dev/parca/pkg/profile"
)

func TestConvertPreservesLocationsAcrossRecordDictionaries(t *testing.T) {
	key := kv.NewKeyMaker()
	native := func(line, limit int64, filename string) *profile.Location {
		mapping := &pb.Mapping{Start: 0x100, Limit: uint64(limit), Offset: 0x10, File: filename, BuildId: "build"}
		mapping.Id = key.MakeMappingID(mapping)
		location := &profile.Location{
			Address: 0x110,
			Mapping: mapping,
			Lines:   []profile.LocationLine{{Line: line}},
		}
		location.ID = key.MakeProfileLocationID(location)
		return location
	}
	line := func(number int64, name string) profile.LocationLine {
		f := &pb.Function{Name: name, SystemName: "_" + name, Filename: "source.py", StartLine: number - 1}
		f.Id = key.MakeFunctionID(f)
		return profile.LocationLine{Line: number, Function: f}
	}
	interpreted := func(lines ...profile.LocationLine) *profile.Location {
		location := &profile.Location{Lines: append([]profile.LocationLine{}, lines...)}
		location.ID = key.MakeProfileLocationID(location)
		return location
	}

	a := native(17, 0x200, "first.so")
	b := native(19, 0x201, "second.so")
	require.Equal(t, a.ID, b.ID)
	inlineA := interpreted(line(20, "child"), line(70, "caller"))
	inlineB := interpreted(line(20, "child"), line(71, "other"))
	unresolved := interpreted()
	empty := &profile.SymbolizedSample{Locations: []*profile.Location{}, Label: map[string]string{}}
	first := &profile.SymbolizedSample{
		Locations: []*profile.Location{a, inlineA, inlineA, inlineB, b, unresolved},
		Value:     7, DiffValue: -2, Label: map[string]string{"service": "first"},
	}
	second := &profile.SymbolizedSample{
		Locations: []*profile.Location{b, inlineB, inlineA, a},
		Value:     5, DiffValue: 3, Label: map[string]string{"service": "second"},
	}
	mem := memory.NewCheckedAllocator(memory.DefaultAllocator)
	t.Cleanup(func() { mem.AssertSize(t, 0) })

	write := func(samples ...*profile.SymbolizedSample) arrow.RecordBatch {
		w := profile.NewWriter(mem, []string{"service"})
		defer w.Release()
		for _, sample := range samples {
			w.LocationsList.Append(true)
			for _, loc := range sample.Locations {
				w.Locations.Append(true)
				w.Addresses.Append(loc.Address)
				if loc.Mapping == nil {
					w.MappingStart.AppendNull()
					w.MappingLimit.AppendNull()
					w.MappingOffset.AppendNull()
					w.MappingFile.AppendNull()
					w.MappingBuildID.AppendNull()
				} else {
					w.MappingStart.Append(loc.Mapping.Start)
					w.MappingLimit.Append(loc.Mapping.Limit)
					w.MappingOffset.Append(loc.Mapping.Offset)
					require.NoError(t, w.MappingFile.Append([]byte(loc.Mapping.File)))
					require.NoError(t, w.MappingBuildID.Append([]byte(loc.Mapping.BuildId)))
				}
				w.Lines.Append(len(loc.Lines) != 0)
				for _, line := range loc.Lines {
					w.Line.Append(true)
					w.LineNumber.Append(line.Line)
					w.ColumnNumber.AppendNull()
					if line.Function == nil {
						w.FunctionName.AppendNull()
						require.NoError(t, w.FunctionSystemName.Append([]byte{}))
						w.FunctionFilename.AppendNull()
						w.FunctionStartLine.AppendNull()
					} else {
						require.NoError(t, w.FunctionName.Append([]byte(line.Function.Name)))
						require.NoError(t, w.FunctionSystemName.Append([]byte(line.Function.SystemName)))
						require.NoError(t, w.FunctionFilename.Append([]byte(line.Function.Filename)))
						w.FunctionStartLine.Append(line.Function.StartLine)
					}
				}
			}
			if sample == first {
				w.Locations.AppendNull()
			}
			if label, ok := sample.Label["service"]; ok {
				require.NoError(t, w.LabelBuildersMap["service"].Append([]byte(label)))
			} else {
				w.LabelBuildersMap["service"].AppendNull()
			}
			w.Value.Append(sample.Value)
			w.Diff.Append(sample.DiffValue)
			w.TimeNanos.Append(0)
			w.Period.Append(1)
		}
		return w.RecordBuilder.NewRecordBatch()
	}

	batch := write(empty, first, empty)
	sliced := batch.NewSlice(1, 3)
	batch.Release()
	other := write(second)
	meta := profile.Meta{Name: "cpu", Period: 1}
	actual, err := NewArrowToProfileConverter(nil, key).Convert(t.Context(),
		profile.Profile{Meta: meta, Samples: []arrow.RecordBatch{sliced, other}})
	sliced.Release()
	other.Release()

	require.NoError(t, err)
	require.Equal(t, profile.OldProfile{Meta: meta, Samples: []*profile.SymbolizedSample{first, empty, second}}, actual)
}
