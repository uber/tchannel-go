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

// timerCounter counts the timers and counters recorded per metric name.
type timerCounter struct {
	mu       sync.Mutex
	timers   map[string]int
	counters map[string]int64
}

func (c *timerCounter) IncCounter(name string, _ map[string]string, value int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.counters == nil {
		c.counters = make(map[string]int64)
	}
	c.counters[name] += value
}

func (c *timerCounter) counter(name string) int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.counters[name]
}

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

// TestUnreadResponseFinishedWhenContextEnds drops the response of a call without reading or
// closing it. The call must be finished (exchange released, latency recorded) when its context ends,
// and not before, or the exchange would stay registered until the connection closes.
func TestUnreadResponseFinishedWhenContextEnds(t *testing.T) {
	stats := &timerCounter{}
	opts := testutils.NewOpts().NoRelay()
	testutils.WithTestServer(t, opts, func(t testing.TB, ts *testutils.TestServer) {
		testutils.RegisterEcho(ts.Server(), nil)
		client := ts.NewClient(testutils.NewOpts().SetStatsReporter(stats))

		ctx, cancel := NewContext(testutils.Timeout(300 * time.Millisecond))
		defer cancel()
		call, err := client.BeginCall(ctx, ts.HostPort(), ts.ServiceName(), "echo", nil)
		require.NoError(t, err)
		require.NoError(t, NewArgWriter(call.Arg2Writer()).Write([]byte("arg2")))
		require.NoError(t, NewArgWriter(call.Arg3Writer()).Write([]byte("arg3")))
		// The response is dropped here: it is never read nor closed.

		assert.Equal(t, 1, outboundExchangeCount(client), "the call is in flight")
		assert.Zero(t, stats.count("outbound.calls.latency"), "the call is not finished before its context ends")

		<-ctx.Done()
		require.Eventually(t, func() bool { return outboundExchangeCount(client) == 0 },
			5*time.Second, 10*time.Millisecond, "the exchange of an unread response must be released")
		assert.Equal(t, 1, stats.count("outbound.calls.latency"), "the latency of the dropped call must be recorded")
		// The call is finished with the context error, not as a success of an unread response.
		assert.Zero(t, stats.counter("outbound.calls.success"), "a dropped call is not a success")
	})
}

// TestUnreadResponseUsesOwnRequestState drops the response in a retry loop and then changes the
// request state, as the loop does for the next attempt and when it recycles the state. The call
// is finished later, when its context ends, and must not see those changes.
func TestUnreadResponseUsesOwnRequestState(t *testing.T) {
	stats := &timerCounter{}
	opts := testutils.NewOpts().NoRelay()
	testutils.WithTestServer(t, opts, func(t testing.TB, ts *testutils.TestServer) {
		testutils.RegisterEcho(ts.Server(), nil)
		client := ts.NewClient(testutils.NewOpts().SetStatsReporter(stats))

		ctx, cancel := NewContext(testutils.Timeout(300 * time.Millisecond))
		defer cancel()
		err := client.RunWithRetry(ctx, func(ctx context.Context, rs *RequestState) error {
			call, err := client.BeginCall(ctx, ts.HostPort(), ts.ServiceName(), "echo", &CallOptions{RequestState: rs})
			if err != nil {
				return err
			}
			if err := NewArgWriter(call.Arg2Writer()).Write([]byte("arg2")); err != nil {
				return err
			}
			if err := NewArgWriter(call.Arg3Writer()).Write([]byte("arg3")); err != nil {
				return err
			}
			// The response is dropped. Pretend that this was a later attempt.
			rs.Attempt = 5
			return nil
		})
		require.NoError(t, err)

		<-ctx.Done()
		require.Eventually(t, func() bool { return outboundExchangeCount(client) == 0 },
			5*time.Second, 10*time.Millisecond, "the exchange of the dropped call must be released")
		assert.Equal(t, 1, stats.count("outbound.calls.latency"))
		assert.Zero(t, stats.counter("outbound.calls.retries"), "the call must use the request state of its own attempt")
	})
}

// TestUnreadResponseWithEmptyRequestState drops the response of a call that has a request state
// that was not made by a retry loop (no retry options), which the finish at the end of the context
// must handle.
func TestUnreadResponseWithEmptyRequestState(t *testing.T) {
	stats := &timerCounter{}
	opts := testutils.NewOpts().NoRelay()
	testutils.WithTestServer(t, opts, func(t testing.TB, ts *testutils.TestServer) {
		testutils.RegisterEcho(ts.Server(), nil)
		client := ts.NewClient(testutils.NewOpts().SetStatsReporter(stats))

		ctx, cancel := NewContext(testutils.Timeout(300 * time.Millisecond))
		defer cancel()
		call, err := client.BeginCall(ctx, ts.HostPort(), ts.ServiceName(), "echo", &CallOptions{RequestState: &RequestState{}})
		require.NoError(t, err)
		require.NoError(t, NewArgWriter(call.Arg2Writer()).Write([]byte("arg2")))
		require.NoError(t, NewArgWriter(call.Arg3Writer()).Write([]byte("arg3")))

		<-ctx.Done()
		require.Eventually(t, func() bool { return stats.count("outbound.calls.latency") == 1 },
			5*time.Second, 10*time.Millisecond, "the dropped call must be finished without panicking")
		require.Eventually(t, func() bool { return outboundExchangeCount(client) == 0 },
			5*time.Second, 10*time.Millisecond, "the exchange must be released")
	})
}

// TestContextEndsWhileWritingRequest lets the deadline pass in the middle of writing the request.
// The writer fails with a timeout and releases the exchange, as it always did. The call is not
// finished by the context callback, which only watches calls whose request was sent: a request that
// failed is reported to the caller (that may retry), and must not later record a latency of the
// whole context for the attempt.
func TestContextEndsWhileWritingRequest(t *testing.T) {
	stats := &timerCounter{}
	opts := testutils.NewOpts().NoRelay()
	testutils.WithTestServer(t, opts, func(t testing.TB, ts *testutils.TestServer) {
		testutils.RegisterEcho(ts.Server(), nil)
		client := ts.NewClient(testutils.NewOpts().SetStatsReporter(stats))

		ctx, cancel := NewContext(testutils.Timeout(200 * time.Millisecond))
		defer cancel()
		call, err := client.BeginCall(ctx, ts.HostPort(), ts.ServiceName(), "echo", nil)
		require.NoError(t, err)
		require.NoError(t, NewArgWriter(call.Arg2Writer()).Write([]byte("arg2")))

		<-ctx.Done()
		err = NewArgWriter(call.Arg3Writer()).Write([]byte("arg3"))
		require.Error(t, err)
		assert.Equal(t, ErrCodeTimeout, GetSystemErrorCode(err), "the write must fail with a timeout")

		require.Eventually(t, func() bool { return outboundExchangeCount(client) == 0 },
			5*time.Second, 10*time.Millisecond, "the exchange must be released")
		assert.Zero(t, stats.count("outbound.calls.latency"), "a call whose request failed is not finished by the context")
	})
}
