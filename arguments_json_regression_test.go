// Copyright (c) 2015 Uber Technologies, Inc.

// Permission is hereby granted, free of charge, to any person obtaining a copy
// of this software and associated documentation files (the "Software"), to deal
// in the Software without restriction, including without limitation the rights
// to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
// copies of the Software, and to permit persons to whom the Software is
// furnished to do so, subject to the following conditions:
//
// The above copyright notice and this permission notice shall be included in
// all copies or substantial portions of the Software.
//
// THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
// IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
// FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
// AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
// LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
// OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN
// THE SOFTWARE.

package tchannel

import (
	"fmt"
	"io"
	"io/ioutil"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReadJSONRoundTripAtBufferBoundaries(t *testing.T) {
	for _, jsonSize := range []int{4095, 4096, 4097, 16383, 16384, 16385, 65536} {
		t.Run(fmt.Sprintf("JSONBytes%d", jsonSize), func(t *testing.T) {
			// Include the two quotes in the JSON value size. WriteJSON adds LF,
			// which must be accepted even when the value ends on a buffer boundary.
			input := strings.Repeat("x", jsonSize-2)
			writer := newWriter()
			require.NoError(t, NewArgWriter(writer, nil).WriteJSON(input))
			require.Len(t, writer.Bytes(), jsonSize+1)
			require.Equal(t, byte('\n'), writer.Bytes()[jsonSize])

			reader := newReader(writer.Bytes())
			var output string
			require.NoError(t, NewArgReader(reader, nil).ReadJSON(&output))
			assert.Equal(t, input, output)
			assert.True(t, reader.closed, "successful reads must close the argument")
		})
	}
}

func TestReadJSONTrailingWhitespace(t *testing.T) {
	for _, trailing := range []struct {
		name string
		data string
	}{
		{name: "none", data: ""},
		{name: "newline", data: "\n"},
		{name: "CRLF", data: "\r\n"},
		{name: "allJSONWhitespace", data: " \t\r\n"},
		{name: "multipleBuffers", data: strings.Repeat(" \t\r\n", 4096)},
	} {
		t.Run(trailing.name, func(t *testing.T) {
			for _, fragmented := range []bool{false, true} {
				t.Run(fmt.Sprintf("oneByteReads=%t", fragmented), func(t *testing.T) {
					input := `{"name":"Foo","value":20756}` + trailing.data
					var reader io.Reader = strings.NewReader(input)
					if fragmented {
						reader = iotest.OneByteReader(reader)
					}
					var output testObject
					require.NoError(t, NewArgReader(ioutil.NopCloser(reader), nil).ReadJSON(&output))
					assert.Equal(t, testObject{Name: "Foo", Value: 20756}, output)
				})
			}
		})
	}
}

func TestReadJSONRejectsTrailingData(t *testing.T) {
	for _, tt := range []struct {
		name string
		data string
	}{
		{name: "secondObject", data: "{}"},
		{name: "secondNull", data: " null"},
		{name: "secondNumber", data: " 42"},
		{name: "garbage", data: " invalid"},
		{name: "NUL", data: "\x00"},
		{name: "nonJSONWhitespace", data: "\u00a0"},
		{name: "unclosedSecondValue", data: " ["},
		{name: "afterMultipleBuffers", data: strings.Repeat(" ", 16384) + "{}"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			reader := newReader([]byte("{}" + tt.data))
			var output map[string]interface{}
			require.Error(t, NewArgReader(reader, nil).ReadJSON(&output))
		})
	}
}

func TestReadJSONEmptyArgument(t *testing.T) {
	reader := newReader(nil)
	var output testObject
	require.NoError(t, NewArgReader(reader, nil).ReadJSON(&output))
	assert.Equal(t, testObject{}, output)
	assert.True(t, reader.closed)
}
