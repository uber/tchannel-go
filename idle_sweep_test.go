// Copyright (c) 2017 Uber Technologies, Inc.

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
	"fmt"
	"strings"
	"testing"
	"time"

	. "github.com/uber/tchannel-go"

	"github.com/uber/tchannel-go/raw"
	"github.com/uber/tchannel-go/testutils"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// peerStatusListener is a test tool used to wait for connections to drop by
// listening to status events from a channel.
type peerStatusListener struct {
	changes chan struct{}
}

func newPeerStatusListener() *peerStatusListener {
	return &peerStatusListener{
		changes: make(chan struct{}, 10),
	}
}

func (pl *peerStatusListener) onStatusChange(p *Peer) {
	pl.changes <- struct{}{}
}

func (pl *peerStatusListener) waitForZeroConnections(t testing.TB, channels ...*Channel) bool {
	for {
		select {
		case <-pl.changes:
			if allConnectionsClosed(channels) {
				return true
			}

		case <-time.After(testutils.Timeout(time.Second)):
			t.Fatalf("Some connections are still open: %s", connectionStatus(channels))
			return false
		}
	}
}

func (pl *peerStatusListener) waitForZeroExchanges(t testing.TB, channels ...*Channel) {
	var (
		isEmpty bool
		status  []string
	)
	if !testutils.WaitFor(testutils.Timeout(time.Second), func() bool {
		isEmpty, status = allExchangesEmpty(channels)
		return isEmpty
	}) {
		t.Fatalf("Some exchanges are still non-empty: %s", strings.Join(status, ", "))
	}
}

func allConnectionsClosed(channels []*Channel) bool {
	for _, ch := range channels {
		if numConnections(ch) != 0 {
			return false
		}
	}

	return true
}

// allExchangesEmpty returns whether none of the channels has an open exchange.
// A sweep skips connections that have pending calls and does not retry until
// the next tick, so the tests must wait for the exchanges of every channel
// that sweeps before they tick.
func allExchangesEmpty(channels []*Channel) (isEmpty bool, status []string) {
	for _, ch := range channels {
		if n := numExchanges(ch); n != 0 {
			status = append(status,
				fmt.Sprintf("%s: %d open", ch.PeerInfo().ProcessName, n))
		}
	}
	return len(status) == 0, status
}

func numConnections(ch *Channel) int {
	rootPeers := ch.RootPeers().Copy()
	count := 0

	for _, peer := range rootPeers {
		in, out := peer.NumConnections()
		count += in + out
	}

	return count
}

// numExchanges returns the number of open exchanges of the channel, including
// the items that a relay is forwarding, which the idle sweep also treats as pending calls.
func numExchanges(ch *Channel) int {
	var num int
	rootPeers := ch.RootPeers().Copy()
	for _, p := range rootPeers {
		state := p.IntrospectState(&IntrospectionOptions{})
		for _, c := range state.InboundConnections {
			num += c.InboundExchange.Count + c.OutboundExchange.Count + c.Relayer.Count
		}
		for _, c := range state.OutboundConnections {
			num += c.InboundExchange.Count + c.OutboundExchange.Count + c.Relayer.Count
		}
	}
	return num
}

func connectionStatus(channels []*Channel) string {
	status := make([]string, 0)
	for _, ch := range channels {
		status = append(status,
			fmt.Sprintf("%s: %d open", ch.PeerInfo().ProcessName, numConnections(ch)))
	}
	return strings.Join(status, ", ")
}

// Validates that inbound idle connections are dropped.
func TestServerBasedSweep(t *testing.T) {
	listener := newPeerStatusListener()
	ctx, cancel := NewContext(time.Second)
	defer cancel()

	serverTicker := testutils.NewFakeTicker()
	clock := testutils.NewStubClock(time.Now())

	serverOpts := testutils.NewOpts().
		SetTimeTicker(serverTicker.New).
		SetIdleCheckInterval(30 * time.Second).
		SetMaxIdleTime(3 * time.Minute).
		SetOnPeerStatusChanged(listener.onStatusChange).
		SetTimeNow(clock.Now).
		NoRelay()

	clientOpts := testutils.NewOpts().
		SetOnPeerStatusChanged(listener.onStatusChange)

	testutils.WithTestServer(t, serverOpts, func(t testing.TB, ts *testutils.TestServer) {
		testutils.RegisterEcho(ts.Server(), nil)

		client := ts.NewClient(clientOpts)
		raw.Call(ctx, client, ts.HostPort(), ts.ServiceName(), "echo", nil, nil)

		// Both server and client now have an active connection. After 3 minutes they
		// should be cleared out by the idle sweep.
		for i := 0; i < 2; i++ {
			clock.Elapse(1 * time.Minute)
			serverTicker.Tick()

			assert.Equal(t, 1, numConnections(ts.Server()))
			assert.Equal(t, 1, numConnections(client))
		}

		// Move the clock forward and trigger the idle poller.
		clock.Elapse(90 * time.Second)
		serverTicker.Tick()
		listener.waitForZeroConnections(t, ts.Server(), client)
	})
}

// Validates that outbound idle connections are dropped.
func TestClientBasedSweep(t *testing.T) {
	listener := newPeerStatusListener()
	ctx, cancel := NewContext(time.Second)
	defer cancel()

	clientTicker := testutils.NewFakeTicker()
	clock := testutils.NewStubClock(time.Now())

	serverOpts := testutils.NewOpts().
		SetOnPeerStatusChanged(listener.onStatusChange).
		NoRelay()

	clientOpts := testutils.NewOpts().
		SetTimeNow(clock.Now).
		SetTimeTicker(clientTicker.New).
		SetMaxIdleTime(3 * time.Minute).
		SetOnPeerStatusChanged(listener.onStatusChange).
		SetIdleCheckInterval(30 * time.Second)

	testutils.WithTestServer(t, serverOpts, func(t testing.TB, ts *testutils.TestServer) {
		testutils.RegisterEcho(ts.Server(), nil)

		client := ts.NewClient(clientOpts)
		raw.Call(ctx, client, ts.HostPort(), ts.ServiceName(), "echo", nil, nil)

		// Both server and client now have an active connection. After 3 minutes they
		// should be cleared out by the idle sweep.
		clientTicker.Tick()

		assert.Equal(t, 1, numConnections(ts.Server()))
		assert.Equal(t, 1, numConnections(client))

		// Move the clock forward and trigger the idle poller.
		clock.Elapse(180 * time.Second)
		clientTicker.Tick()
		listener.waitForZeroConnections(t, ts.Server(), client)
	})
}

// Validates that a relay also disconnects idle connections - both inbound and
// outbound.
func TestRelayBasedSweep(t *testing.T) {
	listener := newPeerStatusListener()
	relayTicker := testutils.NewFakeTicker()
	clock := testutils.NewStubClock(time.Now())

	opts := testutils.NewOpts().
		SetOnPeerStatusChanged(listener.onStatusChange)

	relayOpts := testutils.NewOpts().
		SetTimeNow(clock.Now).
		SetTimeTicker(relayTicker.New).
		SetMaxIdleTime(3 * time.Minute).
		SetIdleCheckInterval(30 * time.Second).
		SetOnPeerStatusChanged(listener.onStatusChange).
		SetDisableServer(). // We create our own server without the idle sweeper.
		SetRelayOnly()
	testutils.WithTestServer(t, relayOpts, func(t testing.TB, ts *testutils.TestServer) {
		server := ts.NewServer(opts)
		testutils.RegisterEcho(server, nil)

		// Make a call to the server via relay, which will establish connections:
		// Client -> Relay -> Server
		client := ts.NewClient(opts)

		// The first call also dials both connections. Use a generous timeout, as
		// the default echo timeout is too tight on a loaded machine and the
		// timed out call would still be pending when the idle sweep runs.
		ctx, cancel := NewContext(testutils.Timeout(5 * time.Second))
		defer cancel()
		sentArg2, sentArg3 := testutils.RandBytes(1000), testutils.RandBytes(1000)
		arg2, arg3, _, err := raw.Call(ctx, client, ts.HostPort(), server.ServiceName(), "echo", sentArg2, sentArg3)
		require.NoError(t, err, "Call via relay failed")
		assert.Equal(t, sentArg2, arg2, "Arg2 mismatch")
		assert.Equal(t, sentArg3, arg3, "Arg3 mismatch")

		// The relay skips connections with pending calls, so wait for it to finish the call too.
		listener.waitForZeroExchanges(t, client, ts.Relay(), server)
		relayTicker.Tick()

		// Relay has 1 inbound + 1 outbound
		assert.Equal(t, 2, numConnections(ts.Relay()))
		assert.Equal(t, 1, numConnections(server))
		assert.Equal(t, 1, numConnections(client))

		// The relay will drop both sides of the connection after 3 minutes of inactivity.
		clock.Elapse(180 * time.Second)
		listener.waitForZeroExchanges(t, client, ts.Relay(), server)

		relayTicker.Tick()
		listener.waitForZeroConnections(t, ts.Relay(), server, client)
	})
}

// Validates that pings do not keep the connection alive.
func TestIdleSweepWithPings(t *testing.T) {
	listener := newPeerStatusListener()
	ctx, cancel := NewContext(time.Second)
	defer cancel()

	clientTicker := testutils.NewFakeTicker()
	clock := testutils.NewStubClock(time.Now())

	serverOpts := testutils.NewOpts().
		SetOnPeerStatusChanged(listener.onStatusChange).
		NoRelay()

	clientOpts := testutils.NewOpts().
		SetTimeNow(clock.Now).
		SetTimeTicker(clientTicker.New).
		SetMaxIdleTime(3 * time.Minute).
		SetIdleCheckInterval(30 * time.Second).
		SetOnPeerStatusChanged(listener.onStatusChange)

	testutils.WithTestServer(t, serverOpts, func(t testing.TB, ts *testutils.TestServer) {
		testutils.RegisterEcho(ts.Server(), nil)

		client := ts.NewClient(clientOpts)
		raw.Call(ctx, client, ts.HostPort(), ts.ServiceName(), "echo", nil, nil)

		// Generate pings every minute.
		for i := 0; i < 2; i++ {
			clock.Elapse(60 * time.Second)
			client.Ping(ctx, ts.HostPort())

			clientTicker.Tick()

			assert.Equal(t, 1, numConnections(ts.Server()))
			assert.Equal(t, 1, numConnections(client))
		}

		clock.Elapse(60 * time.Second)
		clientTicker.Tick()

		// Connections should still drop, regardless of the ping.
		listener.waitForZeroConnections(t, ts.Server(), client)
	})
}

// Validates that when MaxIdleTime isn't set, NewChannel returns an error.
func TestIdleSweepMisconfiguration(t *testing.T) {
	ch, err := NewChannel("svc", &ChannelOptions{
		IdleCheckInterval: time.Duration(30 * time.Second),
	})

	assert.Nil(t, ch, "NewChannel should not return a channel")
	assert.Error(t, err, "NewChannel should fail")
}

func TestIdleSweepIgnoresConnectionsWithCalls(t *testing.T) {
	ctx, cancel := NewContext(time.Second)
	defer cancel()

	clientTicker := testutils.NewFakeTicker()
	clock := testutils.NewStubClock(time.Now())

	listener := newPeerStatusListener()
	// TODO: Log filtering doesn't require the message to be seen.
	serverOpts := testutils.NewOpts().
		AddLogFilter("Skip closing idle Connection as it has pending calls.", 2).
		SetOnPeerStatusChanged(listener.onStatusChange).
		SetTimeNow(clock.Now).
		SetTimeTicker(clientTicker.New).
		SetRelayMaxTimeout(time.Hour).
		SetMaxIdleTime(3 * time.Minute).
		SetIdleCheckInterval(30 * time.Second)

	testutils.WithTestServer(t, serverOpts, func(t testing.TB, ts *testutils.TestServer) {
		var (
			gotCall = make(chan struct{})
			block   = make(chan struct{})
		)
		testutils.RegisterEcho(ts.Server(), func() {
			close(gotCall)
			<-block
		})

		clientOpts := testutils.NewOpts().SetOnPeerStatusChanged(listener.onStatusChange)

		// Client 1 will just ping, so we create a connection that should be closed.
		c1 := ts.NewClient(clientOpts)
		require.True(t, testutils.WaitFor(10*time.Second, func() bool {
			return c1.Ping(ctx, ts.HostPort()) == nil
		}), "Ping failed")

		// Client 2 will make a call that will be blocked. Wait for the call to be received.
		c2CallComplete := make(chan struct{})
		c2 := ts.NewClient(clientOpts)
		go func() {
			testutils.AssertEcho(t, c2, ts.HostPort(), ts.ServiceName())
			close(c2CallComplete)
		}()
		<-gotCall

		// If we are in no-relay mode, we expect 2 connections to the server (from each client).
		// If we are in relay mode, the relay will have the 2 connections from clients + 1 connection to the server.
		check := struct {
			ch            *Channel
			preCloseConns int
			tick          func()
		}{
			ch:            ts.Server(),
			preCloseConns: 2,
			tick: func() {
				clock.Elapse(5 * time.Minute)
				clientTicker.Tick()
			},
		}

		if ts.HasRelay() {
			relay := ts.Relay()
			check.ch = relay
			check.preCloseConns++
			oldTick := check.tick
			check.tick = func() {
				oldTick()

				// The same ticker is being used by the server and the relay
				// so we need to tick it twice.
				clientTicker.Tick()
			}
		}

		assert.Equal(t, check.preCloseConns, check.ch.IntrospectNumConnections(), "Expect connection to client 1 and client 2")

		// Let the idle checker close client 1's connection.
		listener.waitForZeroExchanges(t, c1)

		check.tick()
		listener.waitForZeroConnections(t, c1)

		// Make sure we have only a connection for client 2, which is active.
		// The peer of client 1 reports zero connections as soon as it saw the close, which can be before
		// the channel that closed it removed the connection from its state, so wait for that.
		assert.True(t, testutils.WaitFor(10*time.Second, func() bool {
			state := check.ch.IntrospectState(nil)
			return check.ch.IntrospectNumConnections() == check.preCloseConns-1 && len(state.InactiveConnections) == 0
		}), "Expect connection only to client 2, with all connections active")

		// Unblock the call.
		close(block)
		<-c2CallComplete

		// Since the idle sweep loop and message exchange run concurrently, there is
		// a race between the idle sweep and exchange shutdown. To mitigate this,
		// wait for the exchanges to shut down before triggering the idle sweep.
		listener.waitForZeroExchanges(t, ts.Server(), c2, check.ch)

		check.tick()
		listener.waitForZeroConnections(t, ts.Server(), c2)
	})
}
