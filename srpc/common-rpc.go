package srpc

import (
	"context"
	"io"
	"sync"
	"sync/atomic"

	protobuf_go_lite "github.com/aperturerobotics/protobuf-go-lite"
	"github.com/aperturerobotics/starpc/internal/contextutil"
	"github.com/aperturerobotics/util/broadcast"
	"github.com/pkg/errors"
)

// inlineQueueCap is the number of buffered incoming messages stored inline on
// commonRPC before spilling to a heap ring buffer. Must be a power of two.
const inlineQueueCap = 4

// commonRPC contains common logic between server/client rpc.
type commonRPC struct {
	// ctx is the RPC context, canceled when the RPC is canceled.
	ctx context.Context
	// ctxCancel cancels ctx.
	ctxCancel context.CancelFunc
	// ctxCanceled tracks whether ctxCancel has already been called.
	ctxCanceled atomic.Bool
	// service is the rpc service.
	service string
	// method is the rpc method.
	method string
	// localCompleted tracks if we have sent a completion or cancel locally.
	// note: not guarded by bcast.
	localCompleted atomic.Bool
	// writeMtx serializes outbound packet writes with local completion checks.
	// Lock order: writeMtx may be held across bcast lock/unlock, never vice versa.
	writeMtx sync.Mutex
	// writerPtr publishes the write-once address of writer for lock-free reads.
	writerPtr atomic.Pointer[PacketWriter]
	// bcast guards below fields.
	bcast broadcast.Broadcast
	// writer is the writer to write messages to.
	writer PacketWriter
	// stopCtxWatch stops any parent-context cancellation callback.
	stopCtxWatch func() bool
	// writerClosed is set after writer has been closed locally.
	writerClosed bool
	// localCompleting is set while the local handler is publishing its
	// completion packet and closing the writer.
	localCompleting bool
	// localActive is set while the local handler goroutine may still be inside
	// user code. Resource owners use Wait as a lifetime barrier, so cancellation
	// must not make Wait return while a handler can still touch mux-owned state.
	localActive bool
	// localDone is set after the local handler has completed normally.
	localDone bool
	// inlineQueue stores up to inlineQueueCap payloads without a heap slice.
	inlineQueue [inlineQueueCap][]byte
	// dataQueue holds incoming payloads as a power-of-two ring buffer when
	// buffered depth exceeds inlineQueueCap; nil uses inlineQueue.
	dataQueue [][]byte
	// queueHead is the index of the oldest queued payload.
	queueHead int
	// queueLen is the number of queued payloads.
	queueLen int
	// dataClosed is a flag set after dataQueue is closed.
	// controlled by HandlePacket.
	dataClosed bool
	// remoteErr is an error set by the remote.
	remoteErr error
	// remoteCompleted is set only by an explicit remote CallData completion.
	remoteCompleted bool
}

// initCommonRPC initializes the commonRPC.
func initCommonRPC(ctx context.Context, rpc *commonRPC) {
	rpc.ctx, rpc.ctxCancel = contextutil.WithCancel(ctx)
}

// setWriterLocked records the write-once writer while bcast is held.
func (c *commonRPC) setWriterLocked(writer PacketWriter) {
	c.writer = writer
	if writer != nil {
		c.writerPtr.Store(&c.writer)
	}
}

// loadWriter returns the attached writer without taking bcast.
func (c *commonRPC) loadWriter() PacketWriter {
	if p := c.writerPtr.Load(); p != nil {
		return *p
	}
	return nil
}

// enqueueDataLocked pushes data onto the incoming payload ring buffer.
func (c *commonRPC) enqueueDataLocked(data []byte) {
	// Store small bursts in the inline ring buffer to avoid heap allocation.
	if c.dataQueue == nil {
		if c.queueLen < inlineQueueCap {
			idx := (c.queueHead + c.queueLen) & (inlineQueueCap - 1)
			c.inlineQueue[idx] = data
			c.queueLen++
			return
		}
		buf := make([][]byte, inlineQueueCap*2)
		for i := range inlineQueueCap {
			idx := (c.queueHead + i) & (inlineQueueCap - 1)
			buf[i] = c.inlineQueue[idx]
			c.inlineQueue[idx] = nil
		}
		buf[inlineQueueCap] = data
		c.dataQueue = buf
		c.queueHead = 0
		c.queueLen = inlineQueueCap + 1
		return
	}

	// Double the heap ring buffer only when completely full.
	if c.queueLen == len(c.dataQueue) {
		next := make([][]byte, len(c.dataQueue)*2)
		n := copy(next, c.dataQueue[c.queueHead:])
		copy(next[n:], c.dataQueue[:c.queueHead])
		c.dataQueue = next
		c.queueHead = 0
	}
	idx := (c.queueHead + c.queueLen) & (len(c.dataQueue) - 1)
	c.dataQueue[idx] = data
	c.queueLen++
}

// dequeueDataLocked pops the oldest payload from the ring buffer.
func (c *commonRPC) dequeueDataLocked() ([]byte, bool) {
	// Return early when no payload is buffered.
	if c.queueLen == 0 {
		return nil, false
	}

	// Pop from the inline ring buffer when no heap spill is active.
	if c.dataQueue == nil {
		msg := c.inlineQueue[c.queueHead]
		c.inlineQueue[c.queueHead] = nil
		c.queueHead = (c.queueHead + 1) & (inlineQueueCap - 1)
		c.queueLen--
		if c.queueLen == 0 {
			c.queueHead = 0
		}
		return msg, true
	}

	// Pop from the heap ring buffer and release it once completely drained.
	msg := c.dataQueue[c.queueHead]
	c.dataQueue[c.queueHead] = nil
	c.queueHead = (c.queueHead + 1) & (len(c.dataQueue) - 1)
	c.queueLen--
	if c.queueLen == 0 {
		c.dataQueue = nil
		c.queueHead = 0
	}
	return msg, true
}

// handleCallDataWire decodes a single-field CallData packet into stack-local
// storage so the common streaming path avoids Packet oneof boxing and pooling.
func (c *commonRPC) handleCallDataWire(data []byte) (bool, error) {
	// Match a single length-delimited Packet.call_data field spanning data.
	if len(data) == 0 || data[0] != callDataWireTag {
		return false, nil
	}
	msgStart, postIndex, err := protobuf_go_lite.DecodeLengthDelimited(data, 1)
	if err != nil || postIndex != len(data) {
		return false, nil
	}

	// Decode, validate, and dispatch CallData directly from the stack.
	var cd CallData
	if err := cd.UnmarshalVT(data[msgStart:postIndex]); err != nil {
		return true, err
	}
	if err := cd.Validate(); err != nil {
		return true, err
	}
	return true, c.HandleCallData(&cd)
}

func (c *commonRPC) cancelContext() {
	if c.ctxCanceled.Swap(true) {
		return
	}
	c.ctxCancel()
}

// Context is canceled when the rpc has finished.
func (c *commonRPC) Context() context.Context {
	return c.ctx
}

// Wait waits for the RPC to finish (remote end closed the stream).
func (c *commonRPC) Wait(ctx context.Context) error {
	for {
		var err error
		var waitCh <-chan struct{}
		var rpcCanceled bool
		var localDone bool
		locked := c.bcast.Lock()
		err = c.remoteErr
		rpcCanceled = c.ctx.Err() != nil
		// A canceled stream tells the handler to stop, but it is not proof that
		// the handler has returned. Keep waiting while localActive is true so a
		// caller that releases resources after Wait cannot race in-flight user
		// code still running on the canceled Stream context.
		if c.localActive {
			waitCh = locked.WaitCh()
			locked.Unlock()

			select {
			case <-ctx.Done():
				return context.Canceled
			case <-waitCh:
				continue
			}
		}
		localDone = c.localDone
		if err == nil && !rpcCanceled && !localDone {
			waitCh = locked.WaitCh()
		}
		locked.Unlock()

		if err != nil {
			return err
		}
		if localDone {
			return nil
		}
		if rpcCanceled {
			return context.Canceled
		}

		select {
		case <-ctx.Done():
			return context.Canceled
		case <-waitCh:
		}
	}
}

// ReadOne reads a single message and returns.
//
// returns io.EOF if the stream ended without a packet.
func (c *commonRPC) ReadOne() ([]byte, error) {
	var ctxDone bool
	for {
		var waitCh <-chan struct{}
		locked := c.bcast.Lock()
		if ctxDone && !c.dataClosed {
			// Context was canceled locally before remote completion arrived.
			writer, stopWatch := c.closeLocked(&locked)
			locked.Unlock()
			if stopWatch != nil {
				stopWatch()
			}
			if writer != nil {
				_ = writer.Close()
			}
			return nil, context.Canceled
		}

		// Deliver any already-queued message before reporting stream closure.
		if msg, ok := c.dequeueDataLocked(); ok {
			locked.Unlock()
			return msg, nil
		}

		// Report stream completion or remote error once the queue is drained.
		if c.dataClosed || c.remoteErr != nil {
			err := c.remoteErr
			if err == nil {
				err = io.EOF
			}
			locked.Unlock()
			return nil, err
		}

		waitCh = locked.WaitCh()
		locked.Unlock()

		select {
		case <-c.ctx.Done():
			ctxDone = true
		case <-waitCh:
		}
	}
}

// WriteCallData writes a call data packet.
func (c *commonRPC) WriteCallData(data []byte, dataIsZero, complete bool, err error) error {
	// Serialize writes so CallData packets cannot trail a completion packet.
	c.writeMtx.Lock()
	defer c.writeMtx.Unlock()

	// Enforce single local completion with idempotent bare CloseSend.
	if complete || err != nil {
		if c.localCompleted.Swap(true) {
			if complete && err == nil && len(data) == 0 && !dataIsZero {
				return nil
			}
			return ErrCompleted
		}
	} else if c.localCompleted.Load() {
		return ErrCompleted
	}

	// Fetch the attached writer safely and use constant wire bytes where possible.
	writer := c.loadWriter()
	if writer == nil {
		return ErrNilWriter
	}
	if err == nil && len(data) == 0 {
		if complete && !dataIsZero {
			return writeRawOrPacket(writer, callDataCompleteWirePacket, func() *Packet {
				return NewCallDataPacket(nil, false, true, nil)
			})
		}
		if !complete && dataIsZero {
			return writeRawOrPacket(writer, callDataZeroWirePacket, func() *Packet {
				return NewCallDataPacket(nil, true, false, nil)
			})
		}
	}

	// Fall back to constructing a full CallData packet for non-constant frames.
	outPkt := NewCallDataPacket(data, len(data) == 0 && dataIsZero, complete, err)
	return writer.WritePacket(outPkt)
}

// WriteCallMessage writes msg as a call data packet.
//
// When the writer can encode a packet in place, msg is marshaled once, directly
// into the buffer that is written: the call data and packet around it add only
// their headers. Other writers receive msg marshaled into a call data packet.
func (c *commonRPC) WriteCallMessage(msg Message) error {
	// Send an empty message as a zero-flagged call data packet.
	size := msg.SizeVT()
	if size == 0 {
		return c.WriteCallData(nil, true, false, nil)
	}

	// Serialize writes with local completion so data never follows completion.
	c.writeMtx.Lock()
	defer c.writeMtx.Unlock()
	if c.localCompleted.Load() {
		return ErrCompleted
	}
	writer := c.loadWriter()
	if writer == nil {
		return ErrNilWriter
	}

	// Encode directly into PacketReadWriter without interface or wrapper allocation.
	if prw, ok := writer.(*PacketReadWriter); ok {
		return prw.writeCallDataMessage(msg, size)
	}

	// Encode directly into other PacketMessageWriter implementations in one wrapper.
	if pmw, ok := writer.(PacketMessageWriter); ok {
		pkt := newCallDataMessage(msg, size)
		return pmw.WritePacketMessage(&pkt)
	}

	// Marshal msg for a writer that takes only decoded packets.
	data, err := msg.MarshalVT()
	if err != nil {
		return err
	}
	return writer.WritePacket(NewCallDataPacket(data, false, false, nil))
}

// writeRawOrPacket writes pre-encoded bytes when writer supports raw message
// encoding, falling back to constructing a Packet otherwise.
func writeRawOrPacket(writer PacketWriter, raw rawPacketMessage, makePkt func() *Packet) error {
	if prw, ok := writer.(*PacketReadWriter); ok {
		return prw.writeRawPacket(raw)
	}
	if pmw, ok := writer.(PacketMessageWriter); ok {
		return pmw.WritePacketMessage(raw)
	}
	return writer.WritePacket(makePkt())
}

// HandleStreamClose handles the incoming stream closing w/ optional error.
func (c *commonRPC) HandleStreamClose(closeErr error) {
	// Settle remote closure under the lock and release resources outside it.
	locked := c.bcast.Lock()
	writer, stopWatch := c.handleStreamCloseLocked(&locked, closeErr)
	locked.Unlock()
	if stopWatch != nil {
		stopWatch()
	}
	if writer != nil {
		_ = writer.Close()
	}
}

// HandleCallCancel handles the call cancel packet.
func (c *commonRPC) HandleCallCancel() error {
	// Settle peer cancellation before releasing the transport outside the lock.
	locked := c.bcast.Lock()
	writer, stopWatch := c.handleStreamCloseLocked(&locked, context.Canceled)
	locked.Unlock()
	if stopWatch != nil {
		stopWatch()
	}
	if writer != nil {
		_ = writer.Close()
	}
	return nil
}

// HandleCallData handles the call data packet.
func (c *commonRPC) HandleCallData(pkt *CallData) error {
	// Reject payloads after completion while permitting repeated completion.
	var err error
	locked := c.bcast.Lock()
	if c.dataClosed {
		// If the packet is just indicating the call is complete, ignore it.
		if !pkt.GetComplete() {
			// Otherwise, return ErrCompleted (unexpected packet).
			err = ErrCompleted
		}
		locked.Unlock()
		return err
	}

	// Queue the final payload before publishing its terminal verdict.
	if data := pkt.GetData(); len(data) != 0 || pkt.GetDataIsZero() {
		c.enqueueDataLocked(data)
	}

	// Restore the error's identity independently of its original diagnostic.
	pktErr := pkt.GetError()
	complete := pkt.GetComplete()
	if len(pktErr) != 0 || pkt.GetErrorCode() != ErrorCode_ERROR_CODE_UNKNOWN {
		complete = true
		if c.remoteErr == nil {
			if code := pkt.GetErrorCode(); code != ErrorCode_ERROR_CODE_UNKNOWN {
				c.remoteErr = NewRemoteError(pktErr, append([]ErrorCode{code}, pkt.GetErrorCauses()...)...)
			} else {
				c.remoteErr = errors.New(pktErr)
			}
		}
	}

	// Close readers only after decoding the remote outcome.
	if complete {
		c.dataClosed = true
		if len(pktErr) == 0 && pkt.GetErrorCode() == ErrorCode_ERROR_CODE_UNKNOWN {
			c.remoteCompleted = true
		}
	}

	// Wake blocked readers with the packet and its outcome committed.
	locked.Broadcast()
	locked.Unlock()
	return err
}

func (c *commonRPC) handleStreamCloseLocked(
	locked *broadcast.Locked,
	closeErr error,
) (PacketWriter, func() bool) {
	// Ignore a transport close after both sides already released their state.
	if c.dataClosed && c.writerClosed {
		return nil, c.takeStopCtxWatchLocked()
	}

	// A peer that closes its side reports the end of the stream. Transports
	// disagree on whether they surface that as io.EOF or as no error at all,
	// and it means the same thing either way, so settle it here rather than in
	// each transport. It says nothing about whether a completion preceded it.
	if errors.Is(closeErr, io.EOF) {
		closeErr = nil
	}

	// Retain the transport failure unless a remote verdict already arrived.
	normalRemoteCloseAfterLocalComplete := closeErr == nil && (c.localCompleting || c.localDone)
	if closeErr != nil && c.remoteErr == nil {
		c.remoteErr = closeErr
	}

	// A clean close that arrives with no completion behind it leaves the call
	// without a verdict. Reading io.EOF there says the stream ended in good
	// order, which is the one thing we do not know.
	if closeErr == nil && !normalRemoteCloseAfterLocalComplete && !c.remoteCompleted && c.remoteErr == nil {
		c.remoteErr = ErrClosedBeforeCompletion
	}

	// End readers and cancel unfinished local work before closing its writer.
	c.dataClosed = true
	if !normalRemoteCloseAfterLocalComplete {
		stopWatch := c.takeStopCtxWatchLocked()
		c.cancelContext()
		writer := c.closeWriterLocked()
		locked.Broadcast()
		return writer, stopWatch
	}
	locked.Broadcast()
	return nil, nil
}

// WriteCallCancel writes a call cancel packet.
func (c *commonRPC) WriteCallCancel() error {
	// Serialize writes so cancel cannot interleave with an in-flight message.
	c.writeMtx.Lock()
	defer c.writeMtx.Unlock()

	// Use atomic swap to check and set completion atomically.
	if c.localCompleted.Swap(true) {
		return ErrCompleted
	}
	writer := c.loadWriter()
	if writer == nil {
		return ErrNilWriter
	}
	return writeRawOrPacket(writer, callCancelWirePacket, NewCallCancelPacket)
}

// closeLocked releases resources held by the RPC. A call the remote already
// settled keeps its result: queued messages and the completion stay readable.
func (c *commonRPC) closeLocked(locked *broadcast.Locked) (PacketWriter, func() bool) {
	// Preserve the remote verdict when cancellation releases the call.
	if !c.dataClosed && c.remoteErr == nil {
		c.remoteErr = context.Canceled
	}
	c.dataClosed = true
	c.localCompleted.Store(true)

	// Wake waiters and release writer ownership with the terminal state settled.
	stopWatch := c.takeStopCtxWatchLocked()
	writer := c.closeWriterLocked()
	locked.Broadcast()
	c.cancelContext()
	return writer, stopWatch
}

// takeStopCtxWatchLocked detaches and returns the parent-context watcher callback.
func (c *commonRPC) takeStopCtxWatchLocked() func() bool {
	stop := c.stopCtxWatch
	c.stopCtxWatch = nil
	return stop
}

func (c *commonRPC) closeWriterLocked() PacketWriter {
	if c.writerClosed || c.writer == nil {
		return nil
	}
	c.writerClosed = true
	return c.writer
}

func (c *commonRPC) beginLocalCompletion() {
	locked := c.bcast.Lock()
	c.localCompleted.Store(true)
	c.localCompleting = true
	locked.Unlock()
}

func (c *commonRPC) finishLocalCompletion() {
	// Close the completed writer outside the state lock.
	locked := c.bcast.Lock()
	c.localCompleted.Store(true)
	stopWatch := c.takeStopCtxWatchLocked()
	writer := c.closeWriterLocked()
	locked.Unlock()
	if stopWatch != nil {
		stopWatch()
	}
	if writer != nil {
		_ = writer.Close()
	}

	// Publish handler completion only after the transport cleanup returns.
	locked = c.bcast.Lock()
	c.localCompleting = false
	c.localActive = false
	c.localDone = true
	locked.Broadcast()
	locked.Unlock()
}
