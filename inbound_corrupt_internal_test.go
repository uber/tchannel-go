package tchannel

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestInboundCorruptCallReqFrameReleasedOnce sends a call req whose contents do not match its
// checksum. The reader fails and releases the frame of the initial fragment, and dispatchInbound
// must not release it a second time: the checked frame pool of the env verifies that.
func TestInboundCorruptCallReqFrameReleasedOnce(t *testing.T) {
	for _, relayed := range []bool{false, true} {
		name := "direct"
		if relayed {
			name = "relayed"
		}
		t.Run(name, func(t *testing.T) {
			withBadCallReqEnv(t, relayed, func(env *badCallReqEnv) {
				f := reqHasAll.frameWithParams(t, testCallReqParams{})
				// Change the last byte of the payload (the data of the last argument).
				f.Payload[f.Header.PayloadSize()-1] ^= 0xFF
				env.send(t, f)

				replies := env.ping(t, 2)
				// A direct channel does not reply to a call it could not read; a relayed one rejects it.
				for _, r := range replies {
					assert.Equal(t, messageTypeError, r.Header.messageType)
				}
				require.NotContains(t, env.logs.String(), "panic")
			})
		})
	}
}
