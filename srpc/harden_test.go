package srpc

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"net"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// errReader returns data once and then fails with err.
type errReader struct {
	data []byte
	off  int
	err  error
}

// Read returns slices of data followed by err.
func (r *errReader) Read(p []byte) (int, error) {
	if r.off < len(r.data) {
		n := copy(p, r.data[r.off:])
		r.off += n
		return n, nil
	}
	return 0, r.err
}

// Write discards written bytes.
func (r *errReader) Write(p []byte) (int, error) { return len(p), nil }

// Close does nothing.
func (r *errReader) Close() error { return nil }

// mismatchedSizedMessage reports one size from SizeVT and writes fewer bytes.
type mismatchedSizedMessage struct{}

// SizeVT reports 16 bytes.
func (mismatchedSizedMessage) SizeVT() int { return 16 }

// MarshalToSizedBufferVT writes only 4 bytes.
func (mismatchedSizedMessage) MarshalToSizedBufferVT([]byte) (int, error) { return 4, nil }

// zeroProgressRWC returns 0, nil on Write to test short-write protection.
type zeroProgressRWC struct{}

// Read always returns io.EOF.
func (zeroProgressRWC) Read([]byte) (int, error) { return 0, io.EOF }

// Write makes no progress without returning an error.
func (zeroProgressRWC) Write([]byte) (int, error) { return 0, nil }

// Close does nothing.
func (zeroProgressRWC) Close() error { return nil }

// TestPacketReadWriterTruncatedAndOversizedFrames checks framing error handling,
// boundary frame sizes, and truncated large-frame memory bounds.
func TestPacketReadWriterTruncatedAndOversizedFrames(t *testing.T) {
	// Verify truncated 1..3 byte length prefixes fail with io.ErrUnexpectedEOF.
	for _, n := range []int{1, 2, 3} {
		raw := make([]byte, n)
		raw[0] = 0x05
		err := NewPacketReadWriter(&errReader{data: raw, err: io.EOF}).ReadToHandler(func([]byte) error {
			t.Fatal("handler called on truncated header")
			return nil
		})
		if !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("truncated %d-byte header: got %v, want io.ErrUnexpectedEOF", n, err)
		}
	}

	// Verify clean vs mid-header cancellation error semantics.
	if err := NewPacketReadWriter(&errReader{err: context.Canceled}).ReadToHandler(func([]byte) error {
		t.Fatal("handler called on clean cancel")
		return nil
	}); err != nil {
		t.Fatalf("clean cancel at frame boundary: got %v, want nil", err)
	}
	if err := NewPacketReadWriter(&errReader{data: []byte{1, 2}, err: context.Canceled}).ReadToHandler(func([]byte) error {
		t.Fatal("handler called on mid-header cancel")
		return nil
	}); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("mid-header cancel: got %v, want io.ErrUnexpectedEOF", err)
	}

	// Verify oversized prefixes up to MaxUint32 fail with ErrMessageTooLarge.
	for _, badLen := range []uint32{maxMessageSize + 1, math.MaxUint32} {
		var hdr [4]byte
		binary.LittleEndian.PutUint32(hdr[:], badLen)
		err := NewPacketReadWriter(&errReader{data: hdr[:], err: io.EOF}).ReadToHandler(func([]byte) error {
			t.Fatal("handler called on oversized frame")
			return nil
		})
		if !errors.Is(err, ErrMessageTooLarge) {
			t.Fatalf("len %d: got %v, want ErrMessageTooLarge", badLen, err)
		}
	}

	// Verify truncated large frames return io.ErrUnexpectedEOF without allocating 10 MB.
	for _, tc := range []struct {
		name     string
		declared uint32
		body     []byte
		maxAlloc uint64
	}{
		{name: "10MB-zero-body", declared: maxMessageSize, body: nil, maxAlloc: 32 * 1024},
		{name: "10MB-short-body", declared: maxMessageSize, body: make([]byte, 32), maxAlloc: 256 * 1024},
		{name: "16KB-zero-body", declared: 16 * 1024, body: nil, maxAlloc: 32 * 1024},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := make([]byte, 4+len(tc.body))
			binary.LittleEndian.PutUint32(raw[:4], tc.declared)
			copy(raw[4:], tc.body)

			// Warm up the bufio.Reader pool before measuring heap allocations.
			_ = NewPacketReadWriter(&errReader{err: io.EOF}).ReadToHandler(func([]byte) error { return nil })

			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			err := NewPacketReadWriter(&errReader{data: raw, err: io.EOF}).ReadToHandler(func([]byte) error {
				t.Fatal("handler called on truncated body")
				return nil
			})
			runtime.ReadMemStats(&after)
			if !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Fatalf("got %v, want io.ErrUnexpectedEOF", err)
			}
			if alloc := after.TotalAlloc - before.TotalAlloc; alloc > tc.maxAlloc {
				t.Fatalf("allocated %d bytes for truncated frame, limit %d", alloc, tc.maxAlloc)
			}
		})
	}

	// Verify exact bufioReaderSize, bufioReaderSize+1, and unpooled progressive frames.
	for _, tc := range []struct {
		name    string
		size    int
		maxRead int
	}{
		{name: "exact-bufio-1b-chunks", size: bufioReaderSize, maxRead: 1},
		{name: "over-bufio-7b-chunks", size: bufioReaderSize + 1, maxRead: 7},
		{name: "unpooled-progressive", size: maxPooledFrameSize + 4096, maxRead: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want := nestedTestPayload(tc.size)
			frame := make([]byte, 4+len(want))
			binary.LittleEndian.PutUint32(frame[:4], uint32(len(want))) //nolint:gosec
			copy(frame[4:], want)

			stream := &packetTestStream{reads: *bytes.NewBuffer(frame), maxRead: tc.maxRead}
			var got []byte
			err := NewPacketReadWriter(stream).ReadToHandler(func(data []byte) error {
				// Confirm 3-index slice capacity cannot corrupt trailing reader bytes.
				got = append([]byte(nil), data...)
				return nil
			})
			if err != nil {
				t.Fatalf("ReadToHandler: %v", err)
			}
			if !bytes.Equal(got, want) {
				t.Fatalf("payload mismatch for size %d", tc.size)
			}
		})
	}

	// Verify WritePacketMessage rejects a size mismatch without writing stale bytes.
	sink := &packetTestStream{}
	if err := NewPacketReadWriter(sink).WritePacketMessage(mismatchedSizedMessage{}); err == nil {
		t.Fatal("expected size mismatch error")
	}
	if len(sink.writes) != 0 {
		t.Fatalf("wrote %d bytes on mismatched SizedMessage", len(sink.writes))
	}
}

// TestFastPathWireEquivalence verifies pre-encoded control packets and in-place
// CallData/CallStart encoders produce byte-for-byte identical wire output.
func TestFastPathWireEquivalence(t *testing.T) {
	// Compare fixed control wire constants against generated Packet.MarshalVT.
	controlCases := []struct {
		name string
		raw  rawPacketMessage
		pkt  *Packet
	}{
		{name: "call-cancel", raw: callCancelWirePacket, pkt: NewCallCancelPacket()},
		{name: "call-data-complete", raw: callDataCompleteWirePacket, pkt: NewCallDataPacket(nil, false, true, nil)},
		{name: "call-data-zero", raw: callDataZeroWirePacket, pkt: NewCallDataPacket(nil, true, false, nil)},
	}
	for _, tc := range controlCases {
		want, err := tc.pkt.MarshalVT()
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal([]byte(tc.raw), want) {
			t.Fatalf("%s: got %x, want %x", tc.name, []byte(tc.raw), want)
		}
	}

	// Compare writeCallDataMessage across varint and inline-buffer boundaries.
	for _, size := range []int{1, 127, 128, 240, 260, 16383, 16384, 70000} {
		payload := nestedTestPayload(size)
		wantStream := &packetTestStream{}
		if err := NewPacketReadWriter(wantStream).WritePacket(NewCallDataPacket(payload, false, false, nil)); err != nil {
			t.Fatal(err)
		}
		gotStream := &packetTestStream{}
		if err := NewPacketReadWriter(gotStream).writeCallDataMessage(NewRawMessage(payload, false), len(payload)); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(gotStream.writes, wantStream.writes) {
			t.Fatalf("CallData size %d mismatch", size)
		}
	}

	// Compare writeCallStartMessage across absent, zero-flagged, and sized payloads.
	startCases := []struct {
		name          string
		writeFirstMsg bool
		payload       []byte
	}{
		{name: "absent", writeFirstMsg: false, payload: nil},
		{name: "zero-flagged", writeFirstMsg: true, payload: nil},
		{name: "small-1", writeFirstMsg: true, payload: nestedTestPayload(1)},
		{name: "varint-128", writeFirstMsg: true, payload: nestedTestPayload(128)},
		{name: "inline-edge-240", writeFirstMsg: true, payload: nestedTestPayload(240)},
		{name: "pooled-260", writeFirstMsg: true, payload: nestedTestPayload(260)},
		{name: "varint-16384", writeFirstMsg: true, payload: nestedTestPayload(16384)},
	}
	for _, tc := range startCases {
		wantStream := &packetTestStream{}
		dataIsZero := tc.writeFirstMsg && len(tc.payload) == 0
		if err := NewPacketReadWriter(wantStream).WritePacket(NewCallStartPacket("svc.Test", "Method", tc.payload, dataIsZero)); err != nil {
			t.Fatal(err)
		}
		gotStream := &packetTestStream{}
		var msg SizedMessage
		if len(tc.payload) > 0 {
			msg = NewRawMessage(tc.payload, false)
		}
		if err := NewPacketReadWriter(gotStream).writeCallStartMessage("svc.Test", "Method", msg, len(tc.payload), dataIsZero); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(gotStream.writes, wantStream.writes) {
			t.Fatalf("CallStart %s mismatch", tc.name)
		}
	}
}

// TestCommonRPCRingBufferAndWireEdgeCases checks ring wrap-around, heap spill,
// and HandlePacketData fallback for non-canonical wire encodings.
func TestCommonRPCRingBufferAndWireEdgeCases(t *testing.T) {
	// Exercise inline wrap-around, spill to heap, growth, and full drain reset.
	rpc := NewClientRPC(t.Context(), "service", "method")
	for round := range 3 {
		for i := range 20 {
			payload := []byte{byte(round), byte(i)}
			if err := rpc.HandleCallData(&CallData{Data: payload}); err != nil {
				t.Fatalf("round %d enqueue %d: %v", round, i, err)
			}
			// Interleave pops during the first few messages to exercise wrap-around.
			if i == 2 {
				got, err := rpc.ReadOne()
				if err != nil || !bytes.Equal(got, []byte{byte(round), 0}) {
					t.Fatalf("round %d early pop: got %v, %v", round, got, err)
				}
			}
		}
		for i := 1; i < 20; i++ {
			got, err := rpc.ReadOne()
			if err != nil || !bytes.Equal(got, []byte{byte(round), byte(i)}) {
				t.Fatalf("round %d pop %d: got %v, %v", round, i, got, err)
			}
		}
		if rpc.dataQueue != nil || rpc.queueLen != 0 {
			t.Fatalf("round %d did not reset heap queue: len=%d cap=%d", round, rpc.queueLen, cap(rpc.dataQueue))
		}
	}

	// Verify CallData followed by an unknown trailing field uses the fallback decoder.
	baseData, err := NewCallDataPacket([]byte("hello"), false, false, nil).MarshalVT()
	if err != nil {
		t.Fatal(err)
	}
	// Field 7, wire type 0 (varint), value 1.
	withUnknownField := append(append([]byte(nil), baseData...), 7<<3, 0x01)
	if err := rpc.HandlePacketData(withUnknownField); err != nil {
		t.Fatalf("CallData with trailing unknown field: %v", err)
	}
	got, err := rpc.ReadOne()
	if err != nil || string(got) != "hello" {
		t.Fatalf("read after trailing unknown field = %q, %v", got, err)
	}

	// Verify a repeated oneof overriding CallData with CallCancel honors last-oneof-wins.
	cancelBytes, err := NewCallCancelPacket().MarshalVT()
	if err != nil {
		t.Fatal(err)
	}
	overridden := append(append([]byte(nil), baseData...), cancelBytes...)
	if err := rpc.HandlePacketData(overridden); err != nil {
		t.Fatalf("repeated oneof CallCancel override: %v", err)
	}
	if _, err := rpc.ReadOne(); !errors.Is(err, context.Canceled) {
		t.Fatalf("read after CallCancel override = %v, want context.Canceled", err)
	}
}

// TestStreamConcurrentSendCloseSendCloseRecvRace stresses concurrent MsgSend,
// MsgRecv, CloseSend, and Close on both Client.NewStream and pipeStream.
func TestStreamConcurrentSendCloseSendCloseRecvRace(t *testing.T) {
	// Exercise full server/client streams over pipes under concurrent lifecycle calls.
	m := NewMux()
	h := &benchEchoHandler{serviceID: "race.Echoer", methodIDs: []string{"Bidi"}}
	if err := m.Register(h); err != nil {
		t.Fatal(err)
	}
	client := NewClient(NewServerPipe(NewServer(m)))

	for range 20 {
		strm, err := client.NewStream(t.Context(), "race.Echoer", "Bidi", nil)
		if err != nil {
			t.Fatal(err)
		}

		var wg sync.WaitGroup
		wg.Add(4)
		go func() {
			defer wg.Done()
			msg := NewRawMessage([]byte("ping"), false)
			for range 20 {
				if err := strm.MsgSend(msg); err != nil {
					return
				}
			}
		}()
		go func() {
			defer wg.Done()
			var msg RawMessage
			for range 20 {
				if err := strm.MsgRecv(&msg); err != nil {
					return
				}
			}
		}()
		go func() {
			defer wg.Done()
			_ = strm.CloseSend()
		}()
		go func() {
			defer wg.Done()
			_ = strm.Close()
		}()
		wg.Wait()
	}

	// Exercise pipeStream concurrent MsgSend, MsgRecv, CloseSend, and Close without panicking.
	for range 20 {
		s1, s2 := NewPipeStream(t.Context())
		var wg sync.WaitGroup
		wg.Add(4)
		go func() {
			defer wg.Done()
			msg := NewRawMessage([]byte("pipe"), false)
			for range 20 {
				if err := s1.MsgSend(msg); err != nil {
					return
				}
			}
		}()
		go func() {
			defer wg.Done()
			_ = s1.CloseSend()
		}()
		go func() {
			defer wg.Done()
			var msg RawMessage
			for range 20 {
				if err := s2.MsgRecv(&msg); err != nil {
					return
				}
			}
		}()
		go func() {
			defer wg.Done()
			_ = s2.Close()
		}()
		wg.Wait()
		_ = s1.Close()
	}
}

// TestClientRPCWriteBeforeStartAndConcurrentStartRace verifies writes before or
// racing Start return cleanly without nil-pointer panics or data races.
func TestClientRPCWriteBeforeStartAndConcurrentStartRace(t *testing.T) {
	// Writes before Start must report ErrNilWriter instead of panicking.
	rpc := NewClientRPC(t.Context(), "service", "method")
	if err := rpc.WriteCallData([]byte("x"), false, false, nil); !errors.Is(err, ErrNilWriter) {
		t.Fatalf("WriteCallData before Start = %v, want ErrNilWriter", err)
	}
	if err := rpc.WriteCallMessage(NewRawMessage([]byte("x"), false)); !errors.Is(err, ErrNilWriter) {
		t.Fatalf("WriteCallMessage before Start = %v, want ErrNilWriter", err)
	}
	if err := rpc.WriteCallCancel(); !errors.Is(err, ErrNilWriter) {
		t.Fatalf("WriteCallCancel before Start = %v, want ErrNilWriter", err)
	}

	// Concurrent Start, WriteCallMessage, WriteCallCancel, and Close must be race-free.
	for range 20 {
		c := NewClientRPC(t.Context(), "service", "method")
		writer := NewPacketReadWriter(discardReadWriteCloser{})
		var wg sync.WaitGroup
		wg.Add(3)
		go func() {
			defer wg.Done()
			_ = c.Start(writer, false, nil)
		}()
		go func() {
			defer wg.Done()
			_ = c.WriteCallMessage(NewRawMessage([]byte("race"), false))
		}()
		go func() {
			defer wg.Done()
			c.Close()
		}()
		wg.Wait()
	}
}

// TestClientRPCCancelUnblocksBlockedSendAndStreamContext checks that parent
// context cancellation unblocks a backpressured MsgSend and that NewStream
// exposes a stream context canceled on remote close or local Close.
func TestClientRPCCancelUnblocksBlockedSendAndStreamContext(t *testing.T) {
	// Create a pipe whose server side reads CallStart and then stops reading.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	client := NewClient(func(
		_ context.Context,
		msgHandler PacketDataHandler,
		closeHandler CloseHandler,
	) (PacketWriter, error) {
		srvPipe, cliPipe := net.Pipe()
		go func() {
			defer srvPipe.Close()
			// Read CallStart so Start completes, then block forever until close.
			buf := make([]byte, 256)
			_, _ = srvPipe.Read(buf)
			<-ctx.Done()
		}()
		prw := NewPacketReadWriter(cliPipe)
		go prw.ReadPump(msgHandler, closeHandler)
		return prw, nil
	})

	strm, err := client.NewStream(ctx, "svc", "method", nil)
	if err != nil {
		t.Fatal(err)
	}

	// Block MsgSend on the unbuffered net.Pipe and cancel ctx to unblock it.
	sendDone := make(chan error, 1)
	go func() {
		sendDone <- strm.MsgSend(NewRawMessage([]byte("blocked"), false))
	}()
	time.Sleep(10 * time.Millisecond)
	cancel()

	select {
	case err := <-sendDone:
		if err == nil {
			t.Fatal("expected blocked MsgSend to fail after context cancel")
		}
	case <-time.After(time.Second):
		t.Fatal("blocked MsgSend did not unblock after parent context cancel")
	}

	// Verify NewStream context cancels on local Close even when parent ctx stays live.
	m := NewMux()
	if err := m.Register(&benchEchoHandler{serviceID: "svc", methodIDs: []string{"Bidi"}}); err != nil {
		t.Fatal(err)
	}
	liveClient := NewClient(NewServerPipe(NewServer(m)))
	liveStrm, err := liveClient.NewStream(t.Context(), "svc", "Bidi", nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = liveStrm.Close()
	select {
	case <-liveStrm.Context().Done():
	case <-time.After(time.Second):
		t.Fatal("client stream context did not cancel after Close")
	}
}

// TestServerHandleStreamCancelBeforeCallStartExitsCleanly verifies that
// canceling the server context exits HandleStream even if the peer never writes.
func TestServerHandleStreamCancelBeforeCallStartExitsCleanly(t *testing.T) {
	// Cancel an idle stream before any CallStart arrives.
	srv := NewServer(InvokerFunc(nil))
	srvPipe, cliPipe := net.Pipe()
	defer cliPipe.Close()

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		srv.HandleStream(ctx, srvPipe)
	}()

	time.Sleep(10 * time.Millisecond)
	cancel()

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Server.HandleStream did not exit after context cancellation")
	}

	// Passing an already-canceled context must close the connection immediately.
	srvPipe2, cliPipe2 := net.Pipe()
	defer cliPipe2.Close()
	srv.HandleStream(ctx, srvPipe2)
	if _, err := cliPipe2.Write([]byte{1}); err == nil {
		t.Fatal("expected already-canceled HandleStream to close transport")
	}
}

// TestMuxConcurrentRegisterAndLookupRace verifies concurrent Register,
// HasService, HasServiceMethod, and InvokeMethod are race-free.
func TestMuxConcurrentRegisterAndLookupRace(t *testing.T) {
	m := NewMux()
	h := &benchEchoHandler{serviceID: "svc.A", methodIDs: []string{"Echo", "Bidi"}}
	if err := m.Register(h); err != nil {
		t.Fatal(err)
	}

	var stop atomic.Bool
	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		for !stop.Load() {
			_ = m.Register(&benchEchoHandler{serviceID: "svc.B", methodIDs: []string{"Echo"}})
		}
	}()
	go func() {
		defer wg.Done()
		for range 500 {
			if !m.HasService("svc.A") || !m.HasServiceMethod("svc.A", "Echo") {
				t.Error("expected registered service and method")
				return
			}
			if m.HasServiceMethod("svc.A", "Missing") {
				t.Error("unexpected match for missing method")
				return
			}
		}
		stop.Store(true)
	}()
	go func() {
		defer wg.Done()
		for !stop.Load() {
			_, _ = m.InvokeMethod("svc.Missing", "None", nil)
		}
	}()
	wg.Wait()
}

// TestRwcConnCloseWithDeadlineAndZeroWrite verifies Close returns context.Canceled
// despite a future deadline and Write rejects zero-progress writers.
func TestRwcConnCloseWithDeadlineAndZeroWrite(t *testing.T) {
	// Closing a connection with a future read deadline must report cancellation.
	pr, pw := io.Pipe()
	defer pw.Close()
	conn := NewRwcConn(t.Context(), &blockingRWC{r: pr, w: pw}, nil, nil, 4)
	if err := conn.SetReadDeadline(time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	readErr := make(chan error, 1)
	go func() {
		buf := make([]byte, 16)
		_, err := conn.Read(buf)
		readErr <- err
	}()
	time.Sleep(10 * time.Millisecond)
	_ = conn.Close()
	if err := <-readErr; !errors.Is(err, context.Canceled) {
		t.Fatalf("Read after Close with future deadline = %v, want context.Canceled", err)
	}

	// Writing to a zero-progress io.Writer must return io.ErrShortWrite.
	zeroConn := NewRwcConn(t.Context(), zeroProgressRWC{}, nil, nil, 2)
	defer zeroConn.Close()
	if _, err := zeroConn.Write([]byte("hello")); !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("Write to zero-progress writer = %v, want io.ErrShortWrite", err)
	}
}
