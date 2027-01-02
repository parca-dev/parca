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
	"encoding/binary"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"

	"github.com/parca-dev/parca/pkg/profile"
)

type locationDecoder struct {
	address, mappingStart, mappingLimit, mappingOffset *array.Uint64
	mappingFile, mappingBuildID                        dictionaryStrings
	lines                                              *array.List
	lineNumber, functionStartLine                      *array.Int64
	functionName, functionSystemName, functionFile     dictionaryStrings

	locations  map[locationFields]*profile.Location
	extraLines []byte
}

type locationFields struct {
	address, start, limit, offset uint64
	file, buildID                 int
	lineCount                     int
	firstLine                     lineFields
	inlineLines                   string
}

type lineFields struct {
	line, startLine            int64
	name, systemName, filename int
}

func newLocationDecoder(locations *array.Struct) *locationDecoder {
	d := &locationDecoder{locations: make(map[locationFields]*profile.Location)}
	for i, field := range locations.DataType().(*arrow.StructType).Fields() {
		switch field.Name {
		case "address":
			d.address = locations.Field(i).(*array.Uint64)
		case "mapping_start":
			d.mappingStart = locations.Field(i).(*array.Uint64)
		case "mapping_limit":
			d.mappingLimit = locations.Field(i).(*array.Uint64)
		case "mapping_offset":
			d.mappingOffset = locations.Field(i).(*array.Uint64)
		case "mapping_file":
			d.mappingFile = readDictionaryStrings(locations.Field(i).(*array.Dictionary))
		case "mapping_build_id":
			d.mappingBuildID = readDictionaryStrings(locations.Field(i).(*array.Dictionary))
		case "lines":
			d.lines = locations.Field(i).(*array.List)
		}
	}
	lines := d.lines.ListValues().(*array.Struct)
	for i, field := range lines.DataType().(*arrow.StructType).Fields() {
		switch field.Name {
		case "line":
			d.lineNumber = lines.Field(i).(*array.Int64)
		case "function_name":
			d.functionName = readDictionaryStrings(lines.Field(i).(*array.Dictionary))
		case "function_system_name":
			d.functionSystemName = readDictionaryStrings(lines.Field(i).(*array.Dictionary))
		case "function_filename":
			d.functionFile = readDictionaryStrings(lines.Field(i).(*array.Dictionary))
		case "function_start_line":
			d.functionStartLine = lines.Field(i).(*array.Int64)
		}
	}
	return d
}

func (d *locationDecoder) fields(row int) (locationFields, int) {
	lineStart, lineEnd := d.lines.ValueOffsets(row)
	k := locationFields{
		address:   d.address.Value(row),
		start:     d.mappingStart.Value(row),
		limit:     d.mappingLimit.Value(row),
		offset:    d.mappingOffset.Value(row),
		file:      d.mappingFile.index(row),
		buildID:   d.mappingBuildID.index(row),
		lineCount: int(lineEnd - lineStart),
	}
	if k.lineCount > 0 {
		k.firstLine = d.lineFields(int(lineStart))
	}
	if k.lineCount > 1 {
		d.extraLines = d.extraLines[:0]
		for i := int(lineStart) + 1; i < int(lineEnd); i++ {
			line := d.lineFields(i)
			d.extraLines = binary.AppendVarint(d.extraLines, line.line)
			d.extraLines = binary.AppendVarint(d.extraLines, line.startLine)
			d.extraLines = binary.AppendVarint(d.extraLines, int64(line.name))
			d.extraLines = binary.AppendVarint(d.extraLines, int64(line.systemName))
			d.extraLines = binary.AppendVarint(d.extraLines, int64(line.filename))
		}
		k.inlineLines = string(d.extraLines)
	}
	return k, int(lineStart)
}

func (d *locationDecoder) lineFields(row int) lineFields {
	line := lineFields{
		line:       d.lineNumber.Value(row),
		name:       d.functionName.index(row),
		systemName: d.functionSystemName.index(row),
		filename:   d.functionFile.index(row),
	}
	if d.functionStartLine.IsValid(row) {
		line.startLine = d.functionStartLine.Value(row)
	}
	return line
}

type dictionaryStrings struct {
	column *array.Dictionary
	values []string
}

func readDictionaryStrings(column *array.Dictionary) dictionaryStrings {
	binaryValues := column.Dictionary().(*array.Binary)
	values := make([]string, binaryValues.Len())
	for i := range values {
		values[i] = string(binaryValues.Value(i))
	}
	return dictionaryStrings{column: column, values: values}
}

func (d dictionaryStrings) index(row int) int {
	if d.column.IsNull(row) {
		return -1
	}
	return d.column.GetValueIndex(row)
}

func (d dictionaryStrings) value(index int) string {
	if index < 0 {
		return ""
	}
	return d.values[index]
}
