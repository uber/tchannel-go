package tchannel

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type finishRecorder struct {
	mu     sync.Mutex
	timers map[string]int
}

func (r *finishRecorder) IncCounter(string, map[string]string, int64)  {}
func (r *finishRecorder) UpdateGauge(string, map[string]string, int64) {}
func (r *finishRecorder) RecordTimer(name string, _ map[string]string, _ time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.timers[name]++
}

func (r *finishRecorder) count(name string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.timers[name]
}

func newFinishTestResponse(t *testing.T, rec *finishRecorder) *OutboundCallResponse {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	mexset := newMessageExchangeSet(NullLogger, "test")
	mexset.onAdded = func() {}
	mexset.onRemoved = func() {}
	mex, err := mexset.newExchange(ctx, cancel, DefaultFramePool, messageTypeCallReq, 1, 1)
	require.NoError(t, err)
	response := &OutboundCallResponse{
		timeNow:         time.Now,
		startedAt:       time.Now(),
		statsReporter:   rec,
		commonStatsTags: map[string]string{},
	}
	response.mex = mex
	return response
}

// TestFinishRunsOnce finishes a call twice, as the reader and the context callback could, and
// checks that its stats are recorded once.
func TestFinishRunsOnce(t *testing.T) {
	rec := &finishRecorder{timers: map[string]int{}}
	response := newFinishTestResponse(t, rec)

	response.finish(context.Canceled)
	response.finish(context.Canceled)
	assert.Equal(t, 1, rec.count("outbound.calls.latency"))
	assert.Equal(t, 1, rec.count("outbound.calls.per-attempt.latency"))
}

// TestWatchContextAfterDoneReading arms the context watch of a response that was finished already
// (an early error from the peer), which must not leave a callback behind.
func TestWatchContextAfterDoneReading(t *testing.T) {
	rec := &finishRecorder{timers: map[string]int{}}
	response := newFinishTestResponse(t, rec)

	response.doneReading(nil)
	ctx, cancel := context.WithCancel(context.Background())
	response.watchContext(ctx)
	require.Nil(t, response.stopCtxWatch, "no watch must be armed for a finished response")
	cancel()
	assert.Equal(t, 1, rec.count("outbound.calls.latency"))
}
