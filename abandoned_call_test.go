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

package tchannel_test

import (
	"context"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	. "github.com/uber/tchannel-go"
	"github.com/uber/tchannel-go/raw"
	"github.com/uber/tchannel-go/testutils"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// timerCounter counts the timers recorded per metric name.
type timerCounter struct {
	mu     sync.Mutex
	timers map[string]int
}

func (c *timerCounter) IncCounter(string, map[string]string, int64)  {}
func (c *timerCounter) UpdateGauge(string, map[string]string, int64) {}

func (c *timerCounter) RecordTimer(name string, _ map[string]string, _ time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.timers == nil {
		c.timers = make(map[string]int)
	}
	c.timers[name]++
}

func (c *timerCounter) count(name string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.timers[name]
}

func outboundExchangeCount(ch *Channel) int {
	count := 0
	for _, peer := range ch.IntrospectState(nil).RootPeers {
		for _, conn := range peer.OutboundConnections {
			count += conn.OutboundExchange.Count
		}
	}
	return count
}

// TestAbandonedResponseReleasesCall closes a response reader before the whole
// response was read, while the server keeps streaming. The call must be finished
// (exchange released, latency recorded), the late frames from the server must
// not stall the connection, and the connection must stay usable.
func TestAbandonedResponseReleasesCall(t *testing.T) {
	const (
		chunks    = 64
		chunkSize = 60 * 1024
	)

	stats := &timerCounter{}
	serverDone := make(chan error, 1)

	// A relay would add its own handling of the late frames; test the connection directly.
	opts := testutils.NewOpts().NoRelay()
	testutils.WithTestServer(t, opts, func(t testing.TB, ts *testutils.TestServer) {
		testutils.RegisterEcho(ts.Server(), nil)
		ts.Register(HandlerFunc(func(ctx context.Context, call *InboundCall) {
			serverDone <- streamLargeResponse(call, chunks, chunkSize)
		}), "stream")

		client := ts.NewClient(testutils.NewOpts().SetStatsReporter(stats))
		// A long deadline: only the early close may finish the call.
		ctx, cancel := NewContext(time.Minute)
		defer cancel()

		call, err := client.BeginCall(ctx, ts.HostPort(), ts.ServiceName(), "stream", nil)
		require.NoError(t, err)
		require.NoError(t, NewArgWriter(call.Arg2Writer()).Write(nil))
		require.NoError(t, NewArgWriter(call.Arg3Writer()).Write(nil))

		resp := call.Response()
		var arg2 []byte
		require.NoError(t, NewArgReader(resp.Arg2Reader()).Read(&arg2))
		arg3, err := resp.Arg3Reader()
		require.NoError(t, err)
		_, err = io.ReadFull(arg3, make([]byte, 10))
		require.NoError(t, err)
		assert.Equal(t, 1, outboundExchangeCount(client), "the call is in flight")

		assert.Error(t, arg3.Close(), "closing an unfinished response reports the unread data")

		require.Eventually(t, func() bool { return outboundExchangeCount(client) == 0 },
			5*time.Second, 10*time.Millisecond, "the exchange of an abandoned call must be released")
		assert.Equal(t, 1, stats.count("outbound.calls.latency"), "the latency of the abandoned call must be recorded")

		// The server keeps streaming into an exchange the client no longer has.
		// That must neither stall the connection nor fail the server.
		select {
		case err := <-serverDone:
			assert.NoError(t, err, "the server must be able to finish streaming")
		case <-time.After(10 * time.Second):
			t.Fatal("the server is stuck streaming after the client abandoned the response")
		}

		callCtx, callCancel := NewContext(testutils.Timeout(5 * time.Second))
		defer callCancel()
		_, _, _, err = raw.Call(callCtx, client, ts.HostPort(), ts.ServiceName(), "echo", []byte("arg2"), []byte("arg3"))
		assert.NoError(t, err, "the connection must stay usable after an abandoned call")
	})
}

// streamLargeResponse reads the request and streams chunks of data back.
func streamLargeResponse(call *InboundCall, chunks, chunkSize int) error {
	var arg2, arg3 []byte
	if err := NewArgReader(call.Arg2Reader()).Read(&arg2); err != nil {
		return err
	}
	if err := NewArgReader(call.Arg3Reader()).Read(&arg3); err != nil {
		return err
	}

	resp := call.Response()
	if err := NewArgWriter(resp.Arg2Writer()).Write(nil); err != nil {
		return err
	}
	w, err := resp.Arg3Writer()
	if err != nil {
		return err
	}
	data := []byte(strings.Repeat("x", chunkSize))
	for i := 0; i < chunks; i++ {
		if _, err := w.Write(data); err != nil {
			return err
		}
		if err := w.Flush(); err != nil {
			return err
		}
	}
	return w.Close()
}
