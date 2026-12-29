package srpc

import (
	"bytes"
	"context"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type closeCountingPacketWriter struct {
	closed atomic.Int32
}

type closeCallbackPacketWriter struct {
	closeFn func()
}

type packetRecordingWriter struct {
	packets chan *Packet
	closed  chan struct{}
	once    sync.Once
}

type blockingPacketWriter struct {
	packets      chan *Packet
	releaseWrite chan struct{}
	closed       chan struct{}
	once         sync.Once
}

func (w *closeCountingPacketWriter) WritePacket(*Packet) error {
	return nil
}

func (w *closeCountingPacketWriter) Close() error {
	w.closed.Add(1)
	return nil
}

func (w *closeCallbackPacketWriter) WritePacket(*Packet) error {
	return nil
}

func (w *closeCallbackPacketWriter) Close() error {
	if w.closeFn != nil {
		w.closeFn()
	}
	return nil
}

func newPacketRecordingWriter() *packetRecordingWriter {
	return &packetRecordingWriter{
		packets: make(chan *Packet, 1),
		closed:  make(chan struct{}),
	}
}

func (w *packetRecordingWriter) WritePacket(pkt *Packet) error {
	w.packets <- pkt
	return nil
}

func (w *packetRecordingWriter) Close() error {
	w.once.Do(func() {
		close(w.closed)
	})
	return nil
}

func newBlockingPacketWriter() *blockingPacketWriter {
	return &blockingPacketWriter{
		packets:      make(chan *Packet, 1),
		releaseWrite: make(chan struct{}),
		closed:       make(chan struct{}),
	}
}

func (w *blockingPacketWriter) WritePacket(pkt *Packet) error {
	w.packets <- pkt
	<-w.releaseWrite
	return nil
}

func (w *blockingPacketWriter) Close() error {
	w.once.Do(func() {
		close(w.closed)
	})
	return nil
}

func TestCommonRPCHandleStreamCloseIdempotent(t *testing.T) {
	writer := &closeCountingPacketWriter{}
	rpc := NewServerRPC(context.Background(), InvokerFunc(nil), writer)

	rpc.HandleStreamClose(io.EOF)
	rpc.HandleStreamClose(context.Canceled)

	if got := writer.closed.Load(); got != 1 {
		t.Fatalf("expected writer closed once, got %d", got)
	}
}

func TestCommonRPCCancelContextIdempotent(t *testing.T) {
	var calls atomic.Int32
	rpc := &commonRPC{
		ctx: context.Background(),
		ctxCancel: func() {
			calls.Add(1)
		},
	}

	rpc.cancelContext()
	rpc.cancelContext()

	if got := calls.Load(); got != 1 {
		t.Fatalf("expected context cancel once, got %d", got)
	}
}

func TestCommonRPCHandleStreamCloseClosesWriterOutsideBroadcastLock(t *testing.T) {
	var rpc *ServerRPC
	writerClosedOutsideLock := false
	writer := &closeCallbackPacketWriter{
		closeFn: func() {
			locked, ok := rpc.bcast.TryLock()
			if ok {
				locked.Unlock()
			}
			writerClosedOutsideLock = ok
		},
	}
	rpc = NewServerRPC(context.Background(), InvokerFunc(nil), writer)

	rpc.HandleStreamClose(io.EOF)

	if !writerClosedOutsideLock {
		t.Fatal("expected writer close outside broadcast lock")
	}
}

func TestServerRPCWaitReturnsAfterLocalInvokeCompletion(t *testing.T) {
	writer := newPacketRecordingWriter()
	streamCtxCh := make(chan context.Context, 1)
	invokeErrCh := make(chan string, 1)
	rpc := NewServerRPC(context.Background(), InvokerFunc(func(serviceID, methodID string, strm Stream) (bool, error) {
		if serviceID != "service" || methodID != "method" {
			invokeErrCh <- serviceID + "/" + methodID
		}
		streamCtxCh <- strm.Context()
		return true, nil
	}), writer)

	if err := rpc.HandleCallStart(NewCallStartPacket("service", "method", nil, false).GetCallStart()); err != nil {
		t.Fatalf("handle call start: %v", err)
	}

	waitCtx, waitCancel := context.WithTimeout(context.Background(), time.Second)
	defer waitCancel()
	if err := rpc.Wait(waitCtx); err != nil {
		t.Fatalf("wait: %v", err)
	}

	select {
	case got := <-invokeErrCh:
		t.Fatalf("unexpected invoke target: %s", got)
	default:
	}

	var streamCtx context.Context
	select {
	case streamCtx = <-streamCtxCh:
	case <-time.After(time.Second):
		t.Fatal("invoker did not receive stream context")
	}
	if err := streamCtx.Err(); err != nil {
		t.Fatalf("normal invoke completion canceled stream context: %v", err)
	}

	select {
	case pkt := <-writer.packets:
		callData := pkt.GetCallData()
		if callData == nil || !callData.GetComplete() || callData.GetError() != "" {
			t.Fatalf("expected successful completion packet, got %#v", pkt.GetBody())
		}
	default:
		t.Fatal("expected completion packet")
	}

	select {
	case <-writer.closed:
	default:
		t.Fatal("expected writer closed")
	}
}

func TestServerRPCRemoteCloseAfterLocalCompletionDoesNotCancelStreamContext(t *testing.T) {
	writer := newPacketRecordingWriter()
	streamCtxCh := make(chan context.Context, 1)
	rpc := NewServerRPC(context.Background(), InvokerFunc(func(serviceID, methodID string, strm Stream) (bool, error) {
		streamCtxCh <- strm.Context()
		return true, nil
	}), writer)

	if err := rpc.HandleCallStart(NewCallStartPacket("service", "method", nil, false).GetCallStart()); err != nil {
		t.Fatalf("handle call start: %v", err)
	}

	var streamCtx context.Context
	select {
	case streamCtx = <-streamCtxCh:
	case <-time.After(time.Second):
		t.Fatal("invoker did not receive stream context")
	}
	select {
	case <-writer.closed:
	case <-time.After(time.Second):
		t.Fatal("writer did not close")
	}

	rpc.HandleStreamClose(nil)

	if err := streamCtx.Err(); err != nil {
		t.Fatalf("normal remote close after local completion canceled stream context: %v", err)
	}
	waitCtx, waitCancel := context.WithTimeout(context.Background(), time.Second)
	defer waitCancel()
	if err := rpc.Wait(waitCtx); err != nil {
		t.Fatalf("wait: %v", err)
	}
}

func TestServerRPCWaitDoesNotReturnUntilCanceledInvokeExits(t *testing.T) {
	writer := newPacketRecordingWriter()
	invoked := make(chan struct{})
	ctxCanceled := make(chan struct{})
	releaseInvoke := make(chan struct{})
	rpc := NewServerRPC(context.Background(), InvokerFunc(func(serviceID, methodID string, strm Stream) (bool, error) {
		close(invoked)
		<-strm.Context().Done()
		close(ctxCanceled)
		<-releaseInvoke
		return true, nil
	}), writer)

	if err := rpc.HandleCallStart(NewCallStartPacket("service", "method", nil, false).GetCallStart()); err != nil {
		t.Fatalf("handle call start: %v", err)
	}

	select {
	case <-invoked:
	case <-time.After(time.Second):
		t.Fatal("invoker did not start")
	}

	done := make(chan error, 1)
	go func() {
		done <- rpc.Wait(context.Background())
	}()

	rpc.cancelContext()
	select {
	case <-ctxCanceled:
	case <-time.After(time.Second):
		t.Fatal("invoke context was not canceled")
	}

	select {
	case err := <-done:
		t.Fatalf("wait returned before canceled invoke exited: %v", err)
	default:
	}

	close(releaseInvoke)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("wait after invoke exit: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("wait did not return after invoke exited")
	}
}

func TestServerRPCRemoteCloseDuringLocalCompletionDoesNotCancelStreamContext(t *testing.T) {
	writer := newBlockingPacketWriter()
	streamCtxCh := make(chan context.Context, 1)
	rpc := NewServerRPC(context.Background(), InvokerFunc(func(serviceID, methodID string, strm Stream) (bool, error) {
		streamCtxCh <- strm.Context()
		return true, nil
	}), writer)

	if err := rpc.HandleCallStart(NewCallStartPacket("service", "method", nil, false).GetCallStart()); err != nil {
		t.Fatalf("handle call start: %v", err)
	}

	var streamCtx context.Context
	select {
	case streamCtx = <-streamCtxCh:
	case <-time.After(time.Second):
		t.Fatal("invoker did not receive stream context")
	}
	select {
	case <-writer.packets:
	case <-time.After(time.Second):
		t.Fatal("terminal packet write did not start")
	}

	rpc.HandleStreamClose(nil)

	if err := streamCtx.Err(); err != nil {
		t.Fatalf("normal remote close during local completion canceled stream context: %v", err)
	}
	close(writer.releaseWrite)
	select {
	case <-writer.closed:
	case <-time.After(time.Second):
		t.Fatal("writer did not close")
	}
	waitCtx, waitCancel := context.WithTimeout(context.Background(), time.Second)
	defer waitCancel()
	if err := rpc.Wait(waitCtx); err != nil {
		t.Fatalf("wait: %v", err)
	}
}

func TestServerRPCRemoteErrorDuringLocalCompletionCancelsStreamContext(t *testing.T) {
	writer := newBlockingPacketWriter()
	streamCtxCh := make(chan context.Context, 1)
	rpc := NewServerRPC(context.Background(), InvokerFunc(func(serviceID, methodID string, strm Stream) (bool, error) {
		streamCtxCh <- strm.Context()
		return true, nil
	}), writer)

	if err := rpc.HandleCallStart(NewCallStartPacket("service", "method", nil, false).GetCallStart()); err != nil {
		t.Fatalf("handle call start: %v", err)
	}

	var streamCtx context.Context
	select {
	case streamCtx = <-streamCtxCh:
	case <-time.After(time.Second):
		t.Fatal("invoker did not receive stream context")
	}
	select {
	case <-writer.packets:
	case <-time.After(time.Second):
		t.Fatal("terminal packet write did not start")
	}

	rpc.HandleStreamClose(context.Canceled)

	if err := streamCtx.Err(); err != context.Canceled {
		t.Fatalf("remote error during local completion context error = %v want %v", err, context.Canceled)
	}
	close(writer.releaseWrite)
	waitCtx, waitCancel := context.WithTimeout(context.Background(), time.Second)
	defer waitCancel()
	if err := rpc.Wait(waitCtx); err != context.Canceled {
		t.Fatalf("wait = %v want %v", err, context.Canceled)
	}
}

func TestClientRPCCloseAfterRemoteCompleteClosesWriter(t *testing.T) {
	writer := &closeCountingPacketWriter{}
	rpc := NewClientRPC(context.Background(), "service", "method")
	if err := rpc.Start(writer, false, nil); err != nil {
		t.Fatalf("start: %v", err)
	}
	if err := rpc.HandleCallData(NewCallDataPacket([]byte("ok"), false, true, nil).GetCallData()); err != nil {
		t.Fatalf("handle call data: %v", err)
	}

	rpc.Close()

	if got := writer.closed.Load(); got != 1 {
		t.Fatalf("expected writer closed once, got %d", got)
	}
}

func TestClientRPCCloseClosesWriterOutsideBroadcastLock(t *testing.T) {
	var rpc *ClientRPC
	writerClosedOutsideLock := false
	writer := &closeCallbackPacketWriter{
		closeFn: func() {
			ok := rpc.bcast.TryHoldLock(func(func(), func() <-chan struct{}) {})
			writerClosedOutsideLock = ok
		},
	}
	rpc = NewClientRPC(context.Background(), "service", "method")
	if err := rpc.Start(writer, false, nil); err != nil {
		t.Fatalf("start: %v", err)
	}

	rpc.Close()

	if !writerClosedOutsideLock {
		t.Fatal("expected writer close outside broadcast lock")
	}
}

func TestCommonRPCReadOneQueuedDoesNotAllocate(t *testing.T) {
	msg := []byte("message")
	queue := make([][]byte, 1)
	rpc := NewServerRPC(context.Background(), InvokerFunc(nil), &closeCountingPacketWriter{})

	allocs := testing.AllocsPerRun(1000, func() {
		queue[0] = msg
		rpc.dataQueue = queue

		got, err := rpc.ReadOne()
		if err != nil {
			t.Fatalf("read one: %v", err)
		}
		if !bytes.Equal(got, msg) {
			t.Fatalf("expected %q, got %q", msg, got)
		}
	})

	if allocs != 0 {
		t.Fatalf("expected queued ReadOne to avoid allocations, got %f", allocs)
	}
}

func TestCommonRPCReadOneResetsEmptyQueueCap(t *testing.T) {
	rpc := NewClientRPC(t.Context(), "service", "method")
	for i := range 16 {
		if err := rpc.HandleCallData(&CallData{Data: []byte{byte(i)}}); err != nil {
			t.Fatalf("handle call data %d: %v", i, err)
		}
	}
	if cap(rpc.dataQueue) < 16 {
		t.Fatalf("expected grown dataQueue cap >= 16, got %d", cap(rpc.dataQueue))
	}

	for i := range 16 {
		got, err := rpc.ReadOne()
		if err != nil {
			t.Fatalf("read one %d: %v", i, err)
		}
		if len(got) != 1 || got[0] != byte(i) {
			t.Fatalf("read one %d: got %v, want [%d]", i, got, i)
		}
	}
	if len(rpc.dataQueue) != 0 || cap(rpc.dataQueue) != 0 {
		t.Fatalf("expected drained dataQueue to be reset to nil, got len=%d cap=%d", len(rpc.dataQueue), cap(rpc.dataQueue))
	}
}

func TestHandlePacketDataPooledScratchEdgeCases(t *testing.T) {
	rpc := NewClientRPC(t.Context(), "service", "method")

	// Empty packet bytes must report ErrUnrecognizedPacket.
	if err := rpc.HandlePacketData(nil); !errors.Is(err, ErrUnrecognizedPacket) {
		t.Fatalf("empty packet error = %v, want ErrUnrecognizedPacket", err)
	}

	// Field 2 with an empty CallData body must report ErrEmptyPacket.
	if err := rpc.HandlePacketData([]byte{callDataWireTag, 0x00}); !errors.Is(err, ErrEmptyPacket) {
		t.Fatalf("empty call data error = %v, want ErrEmptyPacket", err)
	}

	// Valid CallData followed by malformed CallData must not leak prior state.
	validData, err := NewCallDataPacket([]byte("hello"), false, false, nil).MarshalVT()
	if err != nil {
		t.Fatal(err)
	}
	if err := rpc.HandlePacketData(validData); err != nil {
		t.Fatalf("valid call data: %v", err)
	}
	got, err := rpc.ReadOne()
	if err != nil || string(got) != "hello" {
		t.Fatalf("read one = %q, %v", got, err)
	}
	if err := rpc.HandlePacketData([]byte{callDataWireTag, 0x05, 0xff}); err == nil {
		t.Fatal("expected error for truncated call data")
	}

	// Subsequent empty CallData must still report ErrEmptyPacket after scratch reset.
	if err := rpc.HandlePacketData([]byte{callDataWireTag, 0x00}); !errors.Is(err, ErrEmptyPacket) {
		t.Fatalf("empty call data after error = %v, want ErrEmptyPacket", err)
	}

	// CallCancel decoded via the non-CallData path must cancel the RPC.
	cancelData, err := NewCallCancelPacket().MarshalVT()
	if err != nil {
		t.Fatal(err)
	}
	if err := rpc.HandlePacketData(cancelData); err != nil {
		t.Fatalf("call cancel: %v", err)
	}
	if _, err := rpc.ReadOne(); !errors.Is(err, context.Canceled) {
		t.Fatalf("read after cancel = %v, want context.Canceled", err)
	}
}

func TestRemoteCloseWithoutCompletionNamesTheMissingCompletion(t *testing.T) {
	writer := &closeCountingPacketWriter{}
	rpc := NewClientRPC(context.Background(), "service", "method")
	if err := rpc.Start(writer, false, nil); err != nil {
		t.Fatalf("start: %v", err)
	}

	// the transport ends the stream in good order with nothing behind it,
	// which is what a dropped completion packet looks like from here.
	rpc.HandleStreamClose(nil)

	_, err := rpc.ReadOne()
	if !errors.Is(err, ErrClosedBeforeCompletion) {
		t.Fatalf("read after a truncated stream reported %v, want the missing completion", err)
	}
	if errors.Is(err, io.EOF) {
		t.Fatalf("read after a truncated stream claims the call ended in good order: %v", err)
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("read after a truncated stream stopped satisfying a cancellation check: %v", err)
	}
	if got := err.Error(); got == context.Canceled.Error() {
		t.Fatalf("read after a truncated stream still claims a cancellation happened: %q", got)
	}
	if err := rpc.Wait(context.Background()); !errors.Is(err, ErrClosedBeforeCompletion) {
		t.Fatalf("wait after a truncated stream reported %v, want the missing completion", err)
	}
}

func TestRemoteCloseReportingEOFNamesTheMissingCompletion(t *testing.T) {
	writer := &closeCountingPacketWriter{}
	rpc := NewClientRPC(context.Background(), "service", "method")
	if err := rpc.Start(writer, false, nil); err != nil {
		t.Fatalf("start: %v", err)
	}

	// rpcstream surfaces the peer's close as io.EOF rather than as no error.
	rpc.HandleStreamClose(io.EOF)

	_, err := rpc.ReadOne()
	if !errors.Is(err, ErrClosedBeforeCompletion) {
		t.Fatalf("read after an EOF close reported %v, want the missing completion", err)
	}
}

func TestRemoteCloseAfterCompletionStillEndsTheStream(t *testing.T) {
	writer := &closeCountingPacketWriter{}
	rpc := NewClientRPC(context.Background(), "service", "method")
	if err := rpc.Start(writer, false, nil); err != nil {
		t.Fatalf("start: %v", err)
	}

	if err := rpc.HandleCallData(&CallData{Complete: true}); err != nil {
		t.Fatalf("handle completion: %v", err)
	}
	rpc.HandleStreamClose(nil)

	if _, err := rpc.ReadOne(); !errors.Is(err, io.EOF) {
		t.Fatalf("read after a completed call reported %v, want the end of the stream", err)
	}
}

func TestClientRPCCloseReportsALocalCancellation(t *testing.T) {
	writer := &closeCountingPacketWriter{}
	rpc := NewClientRPC(context.Background(), "service", "method")
	if err := rpc.Start(writer, false, nil); err != nil {
		t.Fatalf("start: %v", err)
	}

	rpc.Close()

	_, err := rpc.ReadOne()
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("read after a local close reported %v, want a cancellation", err)
	}
	if errors.Is(err, ErrClosedBeforeCompletion) {
		t.Fatalf("a close this side performed was blamed on the remote: %v", err)
	}
}

func TestClientRPCCloseAfterRemoteCompletionKeepsTheResult(t *testing.T) {
	writer := &closeCountingPacketWriter{}
	rpc := NewClientRPC(context.Background(), "service", "method")
	if err := rpc.Start(writer, false, nil); err != nil {
		t.Fatalf("start: %v", err)
	}

	// The remote answers and completes before this side closes the call, as
	// when the RPC's own completion cancels a Start still writing CallStart.
	if err := rpc.HandleCallData(&CallData{Data: []byte("ok"), Complete: true}); err != nil {
		t.Fatalf("handle completion: %v", err)
	}
	rpc.Close()

	data, err := rpc.ReadOne()
	if err != nil || string(data) != "ok" {
		t.Fatalf("read after a close of a completed call = %q, %v", data, err)
	}
	if _, err := rpc.ReadOne(); !errors.Is(err, io.EOF) {
		t.Fatalf("read after the response reported %v, want the end of the stream", err)
	}
}

func BenchmarkHandlePacketData(b *testing.B) {
	payload := bytes.Repeat([]byte("a"), 64)
	dataPkt, err := NewCallDataPacket(payload, false, false, nil).MarshalVT()
	if err != nil {
		b.Fatal(err)
	}
	completePkt, err := NewCallDataPacket(nil, false, true, nil).MarshalVT()
	if err != nil {
		b.Fatal(err)
	}

	b.Run("ClientCallData", func(b *testing.B) {
		rpc := NewClientRPC(b.Context(), "service", "method")
		b.ReportAllocs()
		for b.Loop() {
			if err := rpc.HandlePacketData(dataPkt); err != nil {
				b.Fatal(err)
			}
			if _, err := rpc.ReadOne(); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("ServerCallData", func(b *testing.B) {
		rpc := NewServerRPC(b.Context(), InvokerFunc(nil), &closeCountingPacketWriter{})
		b.ReportAllocs()
		for b.Loop() {
			if err := rpc.HandlePacketData(dataPkt); err != nil {
				b.Fatal(err)
			}
			if _, err := rpc.ReadOne(); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("ClientCallDataComplete", func(b *testing.B) {
		rpc := NewClientRPC(b.Context(), "service", "method")
		b.ReportAllocs()
		for b.Loop() {
			if err := rpc.HandlePacketData(completePkt); err != nil {
				b.Fatal(err)
			}
		}
	})
}
