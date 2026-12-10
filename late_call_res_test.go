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
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func callResFrame(t *testing.T, id uint32, more bool) *Frame {
	f := NewFrame(MaxFramePayloadSize)
	require.NoError(t, f.write(&callRes{id: id}))
	if more {
		f.Payload[_flagsIndex] = hasMoreFragmentsFlag
	}
	return f
}

func callResContinueFrame(t *testing.T, id uint32, more bool) *Frame {
	f := NewFrame(MaxFramePayloadSize)
	require.NoError(t, f.write(&callResContinue{id: id}))

	f.Payload[_flagsIndex] = 0
	if more {
		f.Payload[_flagsIndex] = hasMoreFragmentsFlag
	}
	f.Header.SetPayloadSize(1)
	return f
}

// TestCallResFramesWithoutExchangeDropped sends response frames for calls that have no outbound
// exchange, like a peer that keeps streaming the response of an abandoned or timed out call. They
// must be dropped at debug level, without an info log per frame, and returned to the frame pool
// (withCallReqEnv fails the test if a frame is left outstanding).
func TestCallResFramesWithoutExchangeDropped(t *testing.T) {
	const unknownID = 77

	for _, relayed := range []bool{false, true} {
		name := "direct"
		if relayed {
			// A relay hands the frames of unknown IDs to the outbound exchanges itself.
			name = "relayed"
		}
		t.Run(name, func(t *testing.T) { testCallResFramesWithoutExchangeDropped(t, relayed, unknownID) })
	}
}

func testCallResFramesWithoutExchangeDropped(t *testing.T, relayed bool, unknownID uint32) {
	withCallReqEnv(t, relayed, nil, func(env *badCallReqEnv) {
		env.send(t, callResFrame(t, unknownID, true /* more */))
		env.send(t, callResContinueFrame(t, unknownID, true /* more */))
		env.send(t, callResContinueFrame(t, unknownID, false /* more */))

		// Pings are handled in order, so the frames above were handled once this returns.
		env.ping(t, 2)

		logs := env.logs.String()
		assert.Equal(t, 1, strings.Count(logs, "[D] Dropping messageTypeCallRes["), "the call res is dropped with a debug log")
		assert.Equal(t, 2, strings.Count(logs, "[D] Dropping messageTypeCallResContinue"), "each fragment is dropped with a debug log")
		assert.NotContains(t, logs, "unknown message exchange")
	})
}
