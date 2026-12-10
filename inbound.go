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
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"time"

	"github.com/opentracing/opentracing-go"
	"github.com/opentracing/opentracing-go/ext"
	"github.com/uber/tchannel-go/typed"
	"golang.org/x/net/context"
)

const (
	systemErrorType = "system"
	appErrorType    = "application"
)

var errInboundRequestAlreadyActive = errors.New("inbound request is already active; possible duplicate client id")

// InboundAdmission decides, before a goroutine is started for it, whether an inbound call is accepted.
// See ConnectionOptions.InboundAdmission.
type InboundAdmission func(req InboundAdmissionRequest) (release func(), err error)

// InboundAdmissionRequest describes an inbound call to an InboundAdmission. Fields can be added to it
// without breaking existing InboundAdmission functions.
type InboundAdmissionRequest struct {
	// Service is the name of the called service.
	Service string
	// Method is the first argument of the call (arg1), or empty if it does not fit in the first fragment.
	Method string
	// Caller is the name of the calling service, from the "cn" transport header, or empty if it is not set.
	Caller string
}

// peekMethod returns the method (arg1) of a call from its first fragment without consuming it, or "" if
// the whole of arg1 is not in the first fragment.
func peekMethod(contents *typed.ReadBuffer) string {
	rem := contents.Remaining()
	if len(rem) < 2 {
		return ""
	}
	n := int(binary.BigEndian.Uint16(rem))
	if len(rem) < 2+n {
		return ""
	}
	return string(rem[2 : 2+n])
}

// handleCallReq handles an incoming call request, registering a message
// exchange to receive further fragments for that call, and dispatching it in
// another goroutine
func (c *Connection) handleCallReq(frame *Frame) bool {
	now := c.timeNow()
	switch state := c.readState(); state {
	case connectionActive:
		break
	case connectionStartClose, connectionInboundClosed, connectionClosed:
		c.SendSystemError(frame.Header.ID, callReqSpan(frame), ErrChannelClosed)
		return true
	default:
		panic(fmt.Errorf("unknown connection state for call req: %v", state))
	}

	callReq := new(callReq)
	callReq.id = frame.Header.ID
	initialFragment, err := parseInboundFragment(c.opts.FramePool, frame, callReq)
	if err != nil {
		// The frame is released by the read loop.
		c.rejectBadCallReq(frame, err)
		return true
	}

	var admissionRelease func()
	if admission := c.opts.InboundAdmission; admission != nil {
		var err error
		admissionRelease, err = admission(InboundAdmissionRequest{
			Service: callReq.Service,
			Method:  peekMethod(initialFragment.contents),
			Caller:  callReq.Headers[CallerName],
		})
		// The admission is released here unless the call is handed over to dispatchInbound below.
		defer func() {
			if admissionRelease != nil {
				admissionRelease()
			}
		}()
		if err != nil {
			c.SendSystemError(frame.Header.ID, callReqSpan(frame), err)
			// The frame is released by the read loop.
			return true
		}
	}

	call := new(InboundCall)
	call.conn = c
	call.admissionRelease = admissionRelease
	ctx, cancel := newIncomingContext(c.baseContext, call, callReq.TimeToLive)

	mex, err := c.inbound.newExchange(ctx, cancel, c.opts.FramePool, callReq.messageType(), frame.Header.ID, mexChannelBufferSize)
	if err != nil {
		if err == errDuplicateMex {
			err = errInboundRequestAlreadyActive
		}
		c.log.WithFields(LogField{"header", frame.Header}).Error("Couldn't register exchange.")
		c.protocolError(frame.Header.ID, errInboundRequestAlreadyActive)
		return true
	}

	// Close may have been called between the time we checked the state and us creating the exchange.
	if c.readState() != connectionActive {
		mex.shutdown()
		return true
	}

	response := new(InboundCallResponse)
	response.call = call
	response.calledAt = now
	response.timeNow = c.timeNow
	response.span = c.extractInboundSpan(callReq)
	if response.span != nil {
		mex.ctx = opentracing.ContextWithSpan(mex.ctx, response.span)
	}
	response.mex = mex
	response.conn = c
	response.cancel = cancel
	response.log = c.log.WithFields(LogField{"In-Response", callReq.ID()})
	response.contents = newFragmentingWriter(response.log, response, initialFragment.checksumType.New())
	response.headers = transportHeaders{}
	response.messageForFragment = func(initial bool) message {
		if initial {
			callRes := new(callRes)
			callRes.Headers = response.headers
			callRes.ResponseCode = responseOK
			if response.applicationError {
				callRes.ResponseCode = responseApplicationError
			}
			return callRes
		}

		return new(callResContinue)
	}

	call.mex = mex
	call.initialFragment = initialFragment
	call.serviceName = string(callReq.Service)
	call.headers = callReq.Headers
	call.response = response
	call.log = c.log.WithFields(LogField{"In-Call", callReq.ID()})
	call.messageForFragment = func(initial bool) message { return new(callReqContinue) }
	call.contents = newFragmentingReader(call.log, call)
	call.statsReporter = c.statsReporter
	call.createStatsTags(c.commonStatsTags)

	response.statsReporter = c.statsReporter
	response.commonStatsTags = call.commonStatsTags

	setResponseHeaders(call.headers, response.headers)
	// dispatchInbound releases the admission from now on.
	admissionRelease = nil
	go c.dispatchInbound(c.connID, callReq.ID(), call, frame)
	return false
}

// handleCallReqContinue handles the continuation of a call request, forwarding
// it to the request channel for that request, where it can be pulled during
// defragmentation
func (c *Connection) handleCallReqContinue(frame *Frame) bool {
	if c.dropRejectedCallFragment(frame) {
		return true
	}

	if c.opts.InboundAdmission != nil {
		c.inbound.RLock()
		_, ok := c.inbound.exchanges[frame.Header.ID]
		c.inbound.RUnlock()
		if !ok {
			// A call rejected by InboundAdmission has no exchange, and a client can send many fragments of it,
			// so they are dropped here without the info log that forwardPeerFrame writes for each of them.
			if c.log.Enabled(LogLevelDebug) {
				c.log.Debugf("Dropping %s of a call without an exchange", frame.Header)
			}
			return true
		}
	}

	if err := c.inbound.forwardPeerFrame(frame); err != nil {
		// If forward fails, it's due to a timeout. We can free this frame.
		return true
	}
	return false
}

// rejectBadCallReq replies to the caller of a call request that couldn't be decoded, so the call
// fails right away instead of waiting for its deadline. A caller can send these at will, so
// they are counted and logged at debug level only. The caller must release the frame.
func (c *Connection) rejectBadCallReq(frame *Frame, err error) {
	c.statsReporter.IncCounter("inbound.calls.bad-request", c.commonStatsTags, 1)
	if c.log.Enabled(LogLevelDebug) {
		c.log.WithFields(
			LogField{"header", frame.Header},
			ErrField(err),
		).Debug("Rejecting call request that couldn't be decoded.")
	}

	if hasMoreFragments(frame) {
		c.rejectedCalls.add(frame.Header.ID)
	}
	c.SendSystemError(frame.Header.ID, callReqSpan(frame), NewWrappedSystemError(ErrCodeBadRequest, err))
}

// dropRejectedCallFragment returns true if frame is a follow-up fragment of a call that was
// rejected by rejectBadCallReq, in which case the caller should release it. Such a call has no
// exchange, and the caller can send many fragments of it, so they are dropped without the info
// log that forwarding to an unknown exchange writes for each of them.
func (c *Connection) dropRejectedCallFragment(frame *Frame) bool {
	if !c.rejectedCalls.isRejected(frame.Header.ID, !hasMoreFragments(frame)) {
		return false
	}

	if c.log.Enabled(LogLevelDebug) {
		c.log.Debugf("Dropping %s of a rejected call", frame.Header)
	}
	return true
}

// maxRejectedCalls bounds how many rejected calls a connection remembers.
const maxRejectedCalls = 16

// rejectedCalls tracks the IDs of recently rejected calls that expect more fragments, oldest
// first. It is bounded, so a caller that gets more than maxRejectedCalls calls rejected before
// finishing them only loses the quiet drop for the oldest ones. It is not safe for concurrent
// use, as it is only used by the read loop.
type rejectedCalls struct {
	ids []uint32
}

func (r *rejectedCalls) add(id uint32) {
	for _, existing := range r.ids {
		if existing == id {
			return
		}
	}

	if len(r.ids) == maxRejectedCalls {
		r.ids = append(r.ids[:0], r.ids[1:]...)
	}
	r.ids = append(r.ids, id)
}

// isRejected returns whether id is a rejected call. If last is set, this is the final fragment
// of the call, so id is forgotten.
func (r *rejectedCalls) isRejected(id uint32, last bool) bool {
	for i, existing := range r.ids {
		if existing != id {
			continue
		}

		if last {
			r.ids = append(r.ids[:i], r.ids[i+1:]...)
		}
		return true
	}
	return false
}

func (c *Connection) handleCancel(frame *Frame) bool {
	c.statsReporter.IncCounter("inbound.cancels.requested", c.commonStatsTags, 1)

	if !c.opts.PropagateCancel {
		if c.log.Enabled(LogLevelDebug) {
			c.log.Debugf("Ignoring cancel for %v", frame.Header.ID)
		}
		return true
	}

	c.statsReporter.IncCounter("inbound.cancels.honored", c.commonStatsTags, 1)

	c.inbound.handleCancel(frame)

	// Free the frame, as it's consumed immediately.
	return true
}

// createStatsTags creates the common stats tags, if they are not already created.
func (call *InboundCall) createStatsTags(connectionTags map[string]string) {
	call.commonStatsTags = map[string]string{
		"calling-service": call.CallerName(),
	}
	for k, v := range connectionTags {
		call.commonStatsTags[k] = v
	}
}

// dispatchInbound ispatches an inbound call to the appropriate handler
func (c *Connection) dispatchInbound(_ uint32, _ uint32, call *InboundCall, frame *Frame) {
	defer call.releaseAdmission()

	if call.log.Enabled(LogLevelDebug) {
		call.log.Debugf("Received incoming call for %s from %s", call.ServiceName(), c.remotePeerInfo)
	}

	if err := call.readMethod(); err != nil {
		call.log.WithFields(
			LogField{"remotePeer", c.remotePeerInfo},
			ErrField(err),
		).Error("Couldn't read method.")
		// The initial fragment owns the frame and releases it (once) when it is done. The reader
		// has done that already if it failed while reading, so release through the fragment, not
		// the frame, to avoid releasing the frame twice.
		call.previousFragment.done()
		return
	}

	call.commonStatsTags["endpoint"] = call.methodString
	call.statsReporter.IncCounter("inbound.calls.recvd", call.commonStatsTags, 1)
	if span := call.response.span; span != nil {
		span.SetOperationName(call.methodString)
	}

	// TODO(prashant): This is an expensive way to check for cancellation. Use a heap for timeouts.
	go func() {
		select {
		case <-call.mex.ctx.Done():
			// checking if message exchange timedout or was cancelled
			// only two possible errors at this step:
			// context.DeadlineExceeded
			// context.Canceled
			if call.mex.ctx.Err() != nil {
				call.mex.inboundExpired()
			}
		case <-call.mex.errCh.c:
			if c.log.Enabled(LogLevelDebug) {
				call.log.Debugf("Wait for timeout/cancellation interrupted by error: %v", call.mex.errCh.err)
			}
			// when an exchange errors out, mark the exchange as expired
			// and call cancel so the server handler's context is canceled
			// TODO: move the cancel to the parent context at connnection level
			call.response.cancel()
			call.mex.inboundExpired()
		}
	}()

	// Internal handlers (e.g., introspection) trump all other user-registered handlers on
	// the "tchannel" name.
	if call.ServiceName() == "tchannel" {
		if h := c.internalHandlers.find(call.Method()); h != nil {
			h.Handle(call.mex.ctx, call)
			return
		}
	}

	c.handler.Handle(call.mex.ctx, call)
}

// An InboundCall is an incoming call from a peer
type InboundCall struct {
	reqResReader

	conn             *Connection
	response         *InboundCallResponse
	serviceName      string
	method           []byte
	methodString     string
	admissionRelease func()
	headers          transportHeaders
	statsReporter    StatsReporter
	commonStatsTags  map[string]string
}

// releaseAdmission calls the release function of the admission of the call once.
func (call *InboundCall) releaseAdmission() {
	if release := call.admissionRelease; release != nil {
		call.admissionRelease = nil
		release()
	}
}

// ServiceName returns the name of the service being called
func (call *InboundCall) ServiceName() string {
	return call.serviceName
}

// Method returns the method being called
func (call *InboundCall) Method() []byte {
	return call.method
}

// MethodString returns the method being called as a string.
func (call *InboundCall) MethodString() string {
	return call.methodString
}

// Format the format of the request from the ArgScheme transport header.
func (call *InboundCall) Format() Format {
	return Format(call.headers[ArgScheme])
}

// CallerName returns the caller name from the CallerName transport header.
func (call *InboundCall) CallerName() string {
	return call.headers[CallerName]
}

// ShardKey returns the shard key from the ShardKey transport header.
func (call *InboundCall) ShardKey() string {
	return call.headers[ShardKey]
}

// RoutingKey returns the routing key from the RoutingKey transport header.
func (call *InboundCall) RoutingKey() string {
	return call.headers[RoutingKey]
}

// RoutingDelegate returns the routing delegate from the RoutingDelegate transport header.
func (call *InboundCall) RoutingDelegate() string {
	return call.headers[RoutingDelegate]
}

// LocalPeer returns the local peer information for this call.
func (call *InboundCall) LocalPeer() LocalPeerInfo {
	return call.conn.localPeerInfo
}

// RemotePeer returns the remote peer information for this call.
func (call *InboundCall) RemotePeer() PeerInfo {
	return call.conn.RemotePeerInfo()
}

// Connection returns the underlying raw net connection.
func (call *InboundCall) Connection() net.Conn {
	return call.conn.conn
}

// CallOptions returns a CallOptions struct suitable for forwarding a request.
func (call *InboundCall) CallOptions() *CallOptions {
	return &CallOptions{
		CallerName:      call.CallerName(),
		Format:          call.Format(),
		ShardKey:        call.ShardKey(),
		RoutingDelegate: call.RoutingDelegate(),
		RoutingKey:      call.RoutingKey(),
	}
}

// Reads the entire method name (arg1) from the request stream.
func (call *InboundCall) readMethod() error {
	var arg1 []byte
	if err := NewArgReader(call.arg1Reader()).Read(&arg1); err != nil {
		return call.failed(err)
	}

	call.method = arg1
	call.methodString = string(arg1)
	return nil
}

// Arg2Reader returns an ArgReader to read the second argument.
// The ReadCloser must be closed once the argument has been read.
func (call *InboundCall) Arg2Reader() (ArgReader, error) {
	return call.arg2Reader()
}

// Arg3Reader returns an ArgReader to read the last argument.
// The ReadCloser must be closed once the argument has been read.
func (call *InboundCall) Arg3Reader() (ArgReader, error) {
	return call.arg3Reader()
}

// Response provides access to the InboundCallResponse object which can be used
// to write back to the calling peer
func (call *InboundCall) Response() *InboundCallResponse {
	if call.err != nil {
		// While reading Thrift, we cannot distinguish between malformed Thrift and other errors,
		// and so we may try to respond with a bad request. We should ensure that the response
		// is marked as failed if the request has failed so that we don't try to shutdown the exchange
		// a second time.
		call.response.err = call.err
	}
	return call.response
}

func (call *InboundCall) doneReading(unexpected error) {}

// An InboundCallResponse is used to send the response back to the calling peer
type InboundCallResponse struct {
	reqResWriter

	call   *InboundCall
	cancel context.CancelFunc
	// calledAt is the time the inbound call was routed to the application.
	calledAt         time.Time
	timeNow          func() time.Time
	applicationError bool
	systemError      bool
	headers          transportHeaders
	span             opentracing.Span
	statsReporter    StatsReporter
	commonStatsTags  map[string]string
}

// SendSystemError returns a system error response to the peer.  The call is considered
// complete after this method is called, and no further data can be written.
func (response *InboundCallResponse) SendSystemError(err error) error {
	if response.err != nil {
		return response.err
	}
	// Fail all future attempts to read fragments
	response.state = reqResWriterComplete
	response.systemError = true
	response.setSpanErrorDetails(err)
	response.doneSending()
	response.call.releasePreviousFragment()

	span := CurrentSpan(response.mex.ctx)

	return response.conn.SendSystemError(response.mex.msgID, *span, err)
}

// SetApplicationError marks the response as being an application error.  This method can
// only be called before any arguments have been sent to the calling peer.
func (response *InboundCallResponse) SetApplicationError() error {
	if response.state > reqResWriterPreArg2 {
		return response.failed(errReqResWriterStateMismatch{
			state:         response.state,
			expectedState: reqResWriterPreArg2,
		})
	}
	response.applicationError = true
	response.setSpanErrorDetails(nil)
	return nil
}

// Blackhole indicates no response will be sent, and cleans up any resources
// associated with this request. This allows for services to trigger a timeout in
// clients without holding on to any goroutines on the server.
func (response *InboundCallResponse) Blackhole() {
	response.cancel()
}

// Arg2Writer returns a WriteCloser that can be used to write the second argument.
// The returned writer must be closed once the write is complete.
func (response *InboundCallResponse) Arg2Writer() (ArgWriter, error) {
	if err := NewArgWriter(response.arg1Writer()).Write(nil); err != nil {
		return nil, err
	}
	return response.arg2Writer()
}

// Arg3Writer returns a WriteCloser that can be used to write the last argument.
// The returned writer must be closed once the write is complete.
func (response *InboundCallResponse) Arg3Writer() (ArgWriter, error) {
	return response.arg3Writer()
}

// setSpanErrorDetails sets the span tags for the error type.
func (response *InboundCallResponse) setSpanErrorDetails(err error) {
	if span := response.span; span != nil {
		if response.applicationError || response.systemError {
			errorType := appErrorType
			if response.systemError {
				errorType = systemErrorType
				// if the error is a system error, set the error code as a span tag
				span.SetTag("rpc.tchannel.system_error_code", GetSystemErrorCode(err).MetricsKey())
			}
			span.SetTag("rpc.tchannel.error_type", errorType)
		}
	}
}

// doneSending shuts down the message exchange for this call.
// For incoming calls, the last message is sending the call response.
func (response *InboundCallResponse) doneSending() {
	// TODO(prashant): Move this to when the message is actually being sent.
	now := response.timeNow()

	if span := response.span; span != nil {
		if response.applicationError || response.systemError {
			ext.Error.Set(span, true)
		}
		span.FinishWithOptions(opentracing.FinishOptions{FinishTime: now})
	}

	latency := now.Sub(response.calledAt)
	response.statsReporter.RecordTimer("inbound.calls.latency", response.commonStatsTags, latency)

	if response.systemError {
		// TODO(prashant): Report the error code type as per metrics doc and enable.
		// response.statsReporter.IncCounter("inbound.calls.system-errors", response.commonStatsTags, 1)
	} else if response.applicationError {
		response.statsReporter.IncCounter("inbound.calls.app-errors", response.commonStatsTags, 1)
	} else {
		response.statsReporter.IncCounter("inbound.calls.success", response.commonStatsTags, 1)
	}

	// Cancel the context since the response is complete.
	response.cancel()

	// The message exchange is still open if there are no errors, call shutdown.
	if response.err == nil {
		response.mex.shutdown()
	}
}
