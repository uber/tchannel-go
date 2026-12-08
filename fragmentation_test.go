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
	"bytes"
	"context"
	"io"
	"io/ioutil"
	"sync"
	"testing"

	"github.com/uber/tchannel-go/typed"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testFragmentHeaderSize = 1 /* flags */ + 1 /* checksum type */ + 4 /* CRC32 checksum */

	testFragmentPayloadSize = 10 // enough room for a small payload
	testFragmentSize        = testFragmentHeaderSize + testFragmentPayloadSize
)

func TestFragmentationEmptyArgs(t *testing.T) {
	runFragmentationTest(t, []string{"", "", ""}, buffers([][]byte{{
		0x0000,                                                  // flags
		byte(ChecksumTypeCrc32), 0x0000, 0x0000, 0x0000, 0x0000, // empty checksum
		0x0000, 0x0000, // arg 1 (length no body)
		0x0000, 0x0000, // arg 2 (length no body)
		0x0000, 0x0000, // arg 3 (length no body)
	}}))
}

func TestFragmentationSingleFragment(t *testing.T) {
	runFragmentationTest(t, []string{"A", "B", "C"}, buffers([][]byte{{
		0x0000,                                         // flags
		byte(ChecksumTypeCrc32), 0xa3, 0x83, 0x3, 0x48, // CRC32 checksum
		0x0000, 0x0001, 'A', // arg 1 (length single character body)
		0x0000, 0x0001, 'B', // arg 2 (length single character body)
		0x0000, 0x0001, 'C', // arg 3 (length single character body)
	}}))
}

func TestFragmentationMultipleFragments(t *testing.T) {
	runFragmentationTest(t, []string{"ABCDEFHIJKLM", "NOPQRZTUWXYZ", "012345678"}, buffers(
		[][]byte{{
			0x0001,                                          // has more fragments
			byte(ChecksumTypeCrc32), 0x98, 0x43, 0x9a, 0x45, //  checksum
			0x0000, 0x0008, 'A', 'B', 'C', 'D', 'E', 'F', 'H', 'I'}}, // first 8 bytes of arg 1
		[][]byte{{
			0x0001,                                          // has more fragments
			byte(ChecksumTypeCrc32), 0xaf, 0xb9, 0x9c, 0x98, //  checksum
			0x0000, 0x0004, 'J', 'K', 'L', 'M', // remaining 4 bytes of arg 1
			0x0000, 0x0002, 'N', 'O'}}, // all of arg 2 that fits (2 bytes)
		[][]byte{{
			0x0001,                                          // has more fragments
			byte(ChecksumTypeCrc32), 0x23, 0xae, 0x2f, 0x37, //  checksum
			0x0000, 0x0008, 'P', 'Q', 'R', 'Z', 'T', 'U', 'W', 'X'}}, // more aarg 2
		[][]byte{{
			0x0001,                                          // has more fragments
			byte(ChecksumTypeCrc32), 0xa2, 0x93, 0x74, 0xd8, //  checksum
			0x0000, 0x0002, 'Y', 'Z', // last parts of arg 2
			0x0000, 0x0004, '0', '1', '2', '3'}}, // first parts of arg 3
		[][]byte{{
			0x0000,                                          // no more fragments
			byte(ChecksumTypeCrc32), 0xf3, 0x29, 0xbb, 0xd1, // checksum
			0x0000, 0x0005, '4', '5', '6', '7', '8'}},
	))
}

func TestFragmentationMiddleArgNearFragmentBoundary(t *testing.T) {
	// This covers the case where an argument in the middle ends near the
	// end of a fragment boundary, such that there is not enough room to
	// put another argument in the fragment.  In this case there should be
	// an empty chunk for that argument in the next fragment
	runFragmentationTest(t, []string{"ABCDEF", "NOPQ"}, buffers(
		[][]byte{{
			0x0001,                                          // has more fragments
			byte(ChecksumTypeCrc32), 0xbb, 0x76, 0xfe, 0x69, // CRC32 checksum
			0x0000, 0x0006, 'A', 'B', 'C', 'D', 'E', 'F'}}, // all of arg 1
		[][]byte{{
			0x0000,                                          // no more fragments
			byte(ChecksumTypeCrc32), 0x5b, 0x3c, 0x54, 0xfe, // CRC32 checksum
			0x0000, 0x0000, // empty chunk indicating the end of arg 1
			0x0000, 0x0004, 'N', 'O', 'P', 'Q'}}, // all of arg 2
	))
}

func TestFragmentationMiddleArgOnExactFragmentBoundary(t *testing.T) {
	// This covers the case where an argument in the middle ends exactly at the end of a fragment.
	// Again, there should be an empty chunk for that argument in the next fragment
	runFragmentationTest(t, []string{"ABCDEFGH", "NOPQ"}, buffers(
		[][]byte{{
			0x0001,                                          // has more fragments
			byte(ChecksumTypeCrc32), 0x68, 0xdc, 0xb6, 0x1c, // CRC32 checksum
			0x0000, 0x0008, 'A', 'B', 'C', 'D', 'E', 'F', 'G', 'H'}}, // all of arg 1
		[][]byte{{
			0x0000,                                         // no more fragments
			byte(ChecksumTypeCrc32), 0x32, 0x66, 0xf, 0x25, // CRC32 checksum
			0x0000, 0x0000, // empty chunk indicating the end of arg 1
			0x0000, 0x0004, 'N', 'O', 'P', 'Q'}}, // all of arg 2
	))
}

func TestFragmentationLastArgOnNearFragmentBoundary(t *testing.T) {
	// Covers the case where the last argument ends near a fragment
	// boundary.  No new fragments should get created
	runFragmentationTest(t, []string{"ABCDEF"}, buffers(
		[][]byte{{
			0x0000,                                          // has more fragments
			byte(ChecksumTypeCrc32), 0xbb, 0x76, 0xfe, 0x69, // CRC32 checksum
			0x0000, 0x0006, 'A', 'B', 'C', 'D', 'E', 'F'}}, // all of arg 1
	))
}

func TestFragmentationLastArgOnExactFragmentBoundary(t *testing.T) {
	// Covers the case where the last argument ends exactly on a fragment
	// boundary.  No new fragments should get created
	runFragmentationTest(t, []string{"ABCDEFGH"}, buffers(
		[][]byte{{
			0x0000,                                          // has more fragments
			byte(ChecksumTypeCrc32), 0x68, 0xdc, 0xb6, 0x1c, // CRC32 checksum
			0x0000, 0x0008, 'A', 'B', 'C', 'D', 'E', 'F', 'G', 'H'}}, // all of arg 1
	))
}

func TestFragmentationWriterErrors(t *testing.T) {
	runFragmentationErrorTest(func(w *fragmentingWriter, r *fragmentingReader) {
		// Write without starting argument
		_, err := w.Write([]byte("foo"))
		assert.Error(t, err)
	})

	runFragmentationErrorTest(func(w *fragmentingWriter, r *fragmentingReader) {
		// BeginArgument twice without starting argument
		assert.NoError(t, w.BeginArgument(false /* last */))
		assert.Error(t, w.BeginArgument(false /* last */))
	})

	runFragmentationErrorTest(func(w *fragmentingWriter, r *fragmentingReader) {
		// BeginArgument after writing final argument
		writer, err := w.ArgWriter(true /* last */)
		assert.NoError(t, err)

		assert.NoError(t, NewArgWriter(writer, nil).Write([]byte("hello")))
		assert.Error(t, w.BeginArgument(false /* last */))
	})

	runFragmentationErrorTest(func(w *fragmentingWriter, r *fragmentingReader) {
		// Close without beginning argument
		assert.Error(t, w.Close())
	})
}

func TestFragmentationReaderErrors(t *testing.T) {
	runFragmentationErrorTest(func(w *fragmentingWriter, r *fragmentingReader) {
		// Read without starting argument
		b := make([]byte, 10)
		_, err := r.Read(b)
		assert.Error(t, err)
	})

	runFragmentationErrorTest(func(w *fragmentingWriter, r *fragmentingReader) {
		// Close without beginning argument
		assert.Error(t, r.Close())
	})

	runFragmentationErrorTest(func(w *fragmentingWriter, r *fragmentingReader) {
		// BeginArgument after reading final argument
		writer, err := w.ArgWriter(true /* last */)
		assert.NoError(t, err)
		assert.NoError(t, NewArgWriter(writer, nil).Write([]byte("hello")))

		reader, err := r.ArgReader(true /* last */)
		assert.NoError(t, err)

		var arg []byte
		assert.NoError(t, NewArgReader(reader, nil).Read(&arg))
		assert.Equal(t, "hello", string(arg))
		assert.Error(t, r.BeginArgument(false /* last */))
	})

	runFragmentationErrorTest(func(w *fragmentingWriter, r *fragmentingReader) {
		// Sender sent final argument, but receiver thinks there is more
		writer, err := w.ArgWriter(true /* last */)
		assert.NoError(t, err)
		assert.NoError(t, NewArgWriter(writer, nil).Write([]byte("hello")))

		reader, err := r.ArgReader(false /* last */)
		assert.NoError(t, err)

		var arg []byte
		assert.Error(t, NewArgReader(reader, nil).Read(&arg))
	})

	runFragmentationErrorTest(func(w *fragmentingWriter, r *fragmentingReader) {
		// Close without receiving all data in chunk
		writer, err := w.ArgWriter(true /* last */)
		assert.NoError(t, err)
		assert.NoError(t, NewArgWriter(writer, nil).Write([]byte("hello")))

		assert.NoError(t, r.BeginArgument(true /* last */))
		b := make([]byte, 3)
		_, err = r.Read(b)
		assert.NoError(t, err)
		assert.Equal(t, "hel", string(b))
		assert.Error(t, r.Close())
	})

	runFragmentationErrorTest(func(w *fragmentingWriter, r *fragmentingReader) {
		// Close without receiving all fragments
		writer, err := w.ArgWriter(true /* last */)
		assert.NoError(t, err)
		assert.NoError(t, NewArgWriter(writer, nil).Write([]byte("hello world what's up")))

		assert.NoError(t, r.BeginArgument(true /* last */))
		b := make([]byte, 8)
		_, err = r.Read(b)
		assert.NoError(t, err)
		assert.Equal(t, "hello wo", string(b))
		assert.Error(t, r.Close())
	})

	runFragmentationErrorTest(func(w *fragmentingWriter, r *fragmentingReader) {
		// BeginArgument while argument is in process
		writer, err := w.ArgWriter(true /* last */)
		assert.NoError(t, err)
		assert.NoError(t, NewArgWriter(writer, nil).Write([]byte("hello world what's up")))
		assert.NoError(t, r.BeginArgument(false /* last */))
		assert.Error(t, r.BeginArgument(false /* last */))
	})
}

func TestFragmentationChecksumTypeErrors(t *testing.T) {
	sendCh := make(fragmentChannel, 10)
	recvCh := make(fragmentChannel, 10)
	w := newFragmentingWriter(NullLogger, sendCh, ChecksumTypeCrc32.New())
	r := newFragmentingReader(NullLogger, recvCh)

	// Write two fragments out
	writer, err := w.ArgWriter(true /* last */)
	assert.NoError(t, err)
	assert.NoError(t, NewArgWriter(writer, nil).Write([]byte("hello world what's up")))

	// Intercept and change the checksum type between the first and second fragment
	first := <-sendCh
	recvCh <- first

	second := <-sendCh
	second[1] = byte(ChecksumTypeCrc32C)
	recvCh <- second

	// Attempt to read, should fail
	reader, err := r.ArgReader(true /* last */)
	assert.NoError(t, err)

	var arg []byte
	assert.Error(t, NewArgReader(reader, nil).Read(&arg))
}

func TestFragmentationChecksumMismatch(t *testing.T) {
	sendCh := make(fragmentChannel, 10)
	recvCh := make(fragmentChannel, 10)
	w := newFragmentingWriter(NullLogger, sendCh, ChecksumTypeCrc32.New())
	r := newFragmentingReader(NullLogger, recvCh)

	// Write two fragments out
	writer, err := w.ArgWriter(true /* last */)
	assert.NoError(t, err)
	assert.NoError(t, NewArgWriter(writer, nil).Write([]byte("hello world this is two")))

	// Intercept and change the checksum value in the second fragment
	first := <-sendCh
	recvCh <- first

	second := <-sendCh
	second[2], second[3], second[4], second[5] = 0x01, 0x02, 0x03, 0x04
	recvCh <- second

	// Attempt to read, should fail due to mismatch between local checksum and peer supplied checksum
	reader, err := r.ArgReader(true /* last */)
	assert.NoError(t, err)

	_, err = io.Copy(ioutil.Discard, reader)
	assert.Equal(t, errMismatchedChecksums, err)
}

func runFragmentationErrorTest(f func(w *fragmentingWriter, r *fragmentingReader)) {
	ch := make(fragmentChannel, 10)
	w := newFragmentingWriter(NullLogger, ch, ChecksumTypeCrc32.New())
	r := newFragmentingReader(NullLogger, ch)
	f(w, r)
}

func runFragmentationTest(t *testing.T, args []string, expectedFragments [][]byte) {
	sendCh := make(fragmentChannel, 10)
	recvCh := make(fragmentChannel, 10)

	w := newFragmentingWriter(NullLogger, sendCh, ChecksumTypeCrc32.New())
	r := newFragmentingReader(NullLogger, recvCh)

	var fragments [][]byte
	var actualArgs []string
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for fragment := range sendCh {
			fragments = append(fragments, fragment)
			recvCh <- fragment
		}
	}()

	wg.Add(1)
	go func() {
		defer wg.Done()

		for i := 0; i < len(args)-1; i++ {
			reader, err := r.ArgReader(false /* last */)
			require.NoError(t, err)

			var arg []byte
			require.NoError(t, NewArgReader(reader, nil).Read(&arg))
			actualArgs = append(actualArgs, string(arg))
		}

		reader, err := r.ArgReader(true /* last */)
		require.NoError(t, err)

		var arg []byte
		require.NoError(t, NewArgReader(reader, nil).Read(&arg))
		actualArgs = append(actualArgs, string(arg))
	}()

	for i := 0; i < len(args)-1; i++ {
		writer, err := w.ArgWriter(false /* last */)
		assert.NoError(t, err)
		require.NoError(t, NewArgWriter(writer, nil).Write([]byte(args[i])))
	}
	writer, err := w.ArgWriter(true /* last */)
	assert.NoError(t, err)
	require.NoError(t, NewArgWriter(writer, nil).Write([]byte(args[len(args)-1])))
	close(sendCh)

	wg.Wait()

	assert.Equal(t, args, actualArgs)
	assert.Equal(t, len(expectedFragments), len(fragments), "incorrect number of fragments")
	for i := 0; i < len(expectedFragments); i++ {
		expectedFragment, fragment := expectedFragments[i], fragments[i]
		assert.Equal(t, expectedFragment, fragment, "incorrect fragment %d", i)
	}
}

type fragmentChannel chan []byte

func (ch fragmentChannel) newFragment(initial bool, checksum Checksum) (*writableFragment, error) {
	wbuf := typed.NewWriteBuffer(make([]byte, testFragmentSize))
	fragment := new(writableFragment)
	fragment.flagsRef = wbuf.DeferByte()
	wbuf.WriteSingleByte(byte(checksum.TypeCode()))
	fragment.checksumRef = wbuf.DeferBytes(checksum.Size())
	fragment.checksum = checksum
	fragment.contents = wbuf
	return fragment, wbuf.Err()
}

func (ch fragmentChannel) flushFragment(fragment *writableFragment) error {
	var buf bytes.Buffer
	fragment.contents.FlushTo(&buf)
	ch <- buf.Bytes()
	return nil
}

func (ch fragmentChannel) recvNextFragment(initial bool) (*readableFragment, error) {
	rbuf := typed.NewReadBuffer(<-ch)
	fragment := new(readableFragment)
	fragment.onDone = func() {}
	fragment.flags = rbuf.ReadSingleByte()
	fragment.checksumType = ChecksumType(rbuf.ReadSingleByte())
	fragment.checksum = rbuf.ReadBytes(fragment.checksumType.ChecksumSize())
	fragment.contents = rbuf
	return fragment, rbuf.Err()
}

func (ch fragmentChannel) doneReading(unexpected error) {}
func (ch fragmentChannel) doneSending()                 {}

func buffers(elements ...[][]byte) [][]byte {
	var buffers [][]byte
	for i := range elements {
		buffers = append(buffers, bytes.Join(elements[i], []byte{}))
	}

	return buffers
}

// countingReceiver wraps a fragmentChannel, counting how many times the reader
// reports it is done and how many fragments were released. Once failAfter
// fragments were received (if set), receiving fails with failErr.
type countingReceiver struct {
	fragmentChannel

	failAfter int
	failErr   error

	received  int
	released  int
	doneCalls int
	doneErr   error
}

func (c *countingReceiver) recvNextFragment(initial bool) (*readableFragment, error) {
	if c.failErr != nil && c.received >= c.failAfter {
		return nil, c.failErr
	}
	c.received++
	f, err := c.fragmentChannel.recvNextFragment(initial)
	if f != nil {
		f.onDone = func() { c.released++ }
	}
	return f, err
}

func (c *countingReceiver) doneReading(err error) {
	c.doneCalls++
	c.doneErr = err
}

func newCountingReader(t *testing.T, payload string, recv *countingReceiver) *fragmentingReader {
	recv.fragmentChannel = make(fragmentChannel, 10)
	w := newFragmentingWriter(NullLogger, recv.fragmentChannel, ChecksumTypeCrc32.New())
	writer, err := w.ArgWriter(true /* last */)
	require.NoError(t, err)
	require.NoError(t, NewArgWriter(writer, nil).Write([]byte(payload)))
	return newFragmentingReader(NullLogger, recv)
}

func TestFragmentingReaderAbandonFinishesCall(t *testing.T) {
	t.Run("close with unread data in chunk", func(t *testing.T) {
		recv := &countingReceiver{}
		r := newCountingReader(t, "hello", recv)
		require.NoError(t, r.BeginArgument(true /* last */))
		_, err := r.Read(make([]byte, 3))
		require.NoError(t, err)

		assert.Equal(t, errMoreDataInArgument, r.Close())
		assert.Equal(t, 1, recv.doneCalls, "the call must be finished")
		assert.Equal(t, errMoreDataInArgument, recv.doneErr)
		assert.Equal(t, recv.received, recv.released, "the current fragment must be released")
	})

	t.Run("close with more fragments expected", func(t *testing.T) {
		recv := &countingReceiver{}
		r := newCountingReader(t, "hello world what's up", recv)
		require.NoError(t, r.BeginArgument(true /* last */))
		_, err := r.Read(make([]byte, 8))
		require.NoError(t, err)

		assert.Equal(t, errExpectedMoreArguments, r.Close())
		assert.Equal(t, 1, recv.doneCalls, "the call must be finished")
		assert.Equal(t, errExpectedMoreArguments, recv.doneErr)
		assert.Equal(t, recv.received, recv.released, "the current fragment must be released")
	})

	t.Run("close of a non-last argument with no more fragments", func(t *testing.T) {
		recv := &countingReceiver{}
		r := newCountingReader(t, "hello", recv)
		require.NoError(t, r.BeginArgument(false /* last */))
		b := make([]byte, 5)
		_, err := io.ReadFull(r, b)
		require.NoError(t, err)

		assert.Equal(t, errNoMoreFragments, r.Close())
		assert.Equal(t, 1, recv.doneCalls, "the call must be finished")
		assert.Equal(t, errNoMoreFragments, recv.doneErr)
		assert.Equal(t, recv.received, recv.released, "the current fragment must be released")
	})

	t.Run("fragment wait fails", func(t *testing.T) {
		recv := &countingReceiver{failAfter: 1, failErr: context.DeadlineExceeded}
		r := newCountingReader(t, "hello world what's up", recv)
		require.NoError(t, r.BeginArgument(true /* last */))

		_, err := io.Copy(ioutil.Discard, r)
		assert.Equal(t, context.DeadlineExceeded, err)
		assert.Equal(t, 1, recv.doneCalls, "the call must be finished when the wait fails")
		assert.Equal(t, context.DeadlineExceeded, recv.doneErr)
		assert.Equal(t, recv.received, recv.released, "the current fragment must be released")

		// Closing afterwards must not finish the call again.
		_ = r.Close()
		assert.Equal(t, 1, recv.doneCalls, "the call must be finished only once")
	})

	t.Run("full read finishes once", func(t *testing.T) {
		recv := &countingReceiver{}
		r := newCountingReader(t, "hello", recv)
		require.NoError(t, r.BeginArgument(true /* last */))

		b, err := ioutil.ReadAll(r)
		require.NoError(t, err)
		assert.Equal(t, "hello", string(b))
		assert.NoError(t, r.Close())
		assert.Equal(t, 1, recv.doneCalls)
		assert.NoError(t, recv.doneErr)
	})
}

func TestFragmentingReaderCorruptFramesFinishCall(t *testing.T) {
	const payload = "hello world this is two"

	tests := []struct {
		msg     string
		mutate  func(i int, frame []byte) []byte
		wantErr error
	}{
		{
			msg: "checksum mismatch in second fragment",
			mutate: func(i int, frame []byte) []byte {
				if i == 1 {
					frame[2], frame[3], frame[4], frame[5] = 0x01, 0x02, 0x03, 0x04
				}
				return frame
			},
			wantErr: errMismatchedChecksums,
		},
		{
			msg: "checksum type changes in second fragment",
			mutate: func(i int, frame []byte) []byte {
				if i == 1 {
					frame[1] = byte(ChecksumTypeNone)
				}
				return frame
			},
			wantErr: errMismatchedChecksumTypes,
		},
		{
			msg: "chunk size exceeds the fragment",
			mutate: func(i int, frame []byte) []byte {
				if i == 0 {
					frame[6], frame[7] = 0xff, 0xff
				}
				return frame
			},
			wantErr: errChunkExceedsFragmentSize,
		},
		{
			msg: "trailing byte too short for a chunk size",
			mutate: func(i int, frame []byte) []byte {
				if i == 0 {
					return append(frame, 0x01)
				}
				return frame
			},
			wantErr: typed.ErrEOF,
		},
	}

	for _, tt := range tests {
		t.Run(tt.msg, func(t *testing.T) {
			recv := &countingReceiver{}
			recv.fragmentChannel = make(fragmentChannel, 10)
			w := newFragmentingWriter(NullLogger, recv.fragmentChannel, ChecksumTypeCrc32.New())
			writer, err := w.ArgWriter(true /* last */)
			require.NoError(t, err)
			require.NoError(t, NewArgWriter(writer, nil).Write([]byte(payload)))

			// Intercept the fragments and corrupt them.
			frames := make(fragmentChannel, 10)
			numFragments := 0
			for i := 0; len(recv.fragmentChannel) > 0; i++ {
				frame := <-recv.fragmentChannel
				frames <- tt.mutate(i, frame)
				numFragments++
			}
			recv.fragmentChannel = frames
			// The mutations target the first and second fragments.
			require.GreaterOrEqual(t, numFragments, 2, "the payload must be split into several fragments")

			r := newFragmentingReader(NullLogger, recv)
			reader, err := r.ArgReader(true /* last */)
			if err == nil {
				_, err = io.Copy(ioutil.Discard, reader)
			}
			assert.Equal(t, tt.wantErr, err)
			assert.Equal(t, 1, recv.doneCalls, "the call must be finished on a corrupt frame")
			assert.Equal(t, tt.wantErr, recv.doneErr)
			assert.Equal(t, recv.received, recv.released, "the current fragment must be released")
		})
	}
}

func TestFragmentingReaderDoneReadingIsIdempotent(t *testing.T) {
	recv := &countingReceiver{}
	r := newCountingReader(t, "hello", recv)

	r.doneReading(nil)
	r.doneReading(errMoreDataInArgument)

	assert.Equal(t, 1, recv.doneCalls, "the receiver must be told only once")
	assert.NoError(t, recv.doneErr, "the first result wins")
}

// TestFragmentingReaderMisuseFinishesCall makes sure that a reader that fails because it was used
// wrongly finishes the call, as it is not usable afterwards.
func TestFragmentingReaderMisuseFinishesCall(t *testing.T) {
	t.Run("begin an argument while reading one", func(t *testing.T) {
		recv := &countingReceiver{}
		r := newCountingReader(t, "hello", recv)
		require.NoError(t, r.BeginArgument(true /* last */))
		assert.Equal(t, errAlreadyReadingArgument, r.BeginArgument(true /* last */))
		assert.Equal(t, 1, recv.doneCalls)
		assert.Equal(t, recv.received, recv.released)
	})

	t.Run("begin an argument of a complete reader", func(t *testing.T) {
		recv := &countingReceiver{}
		r := newCountingReader(t, "hello", recv)
		require.NoError(t, r.BeginArgument(true /* last */))
		_, err := io.ReadFull(r, make([]byte, 5))
		require.NoError(t, err)
		require.NoError(t, r.Close())
		require.Equal(t, 1, recv.doneCalls)

		assert.Equal(t, errComplete, r.BeginArgument(true /* last */))
		assert.Equal(t, 1, recv.doneCalls, "the call is finished once")
	})

	t.Run("read without an argument", func(t *testing.T) {
		recv := &countingReceiver{}
		r := newCountingReader(t, "hello", recv)
		_, err := r.Read(make([]byte, 1))
		assert.Equal(t, errNotReadingArgument, err)
		assert.Equal(t, 1, recv.doneCalls)
	})

	t.Run("close without an argument", func(t *testing.T) {
		recv := &countingReceiver{}
		r := newCountingReader(t, "hello", recv)
		assert.Equal(t, errNotReadingArgument, r.Close())
		assert.Equal(t, 1, recv.doneCalls)
	})
}
