package srpc

import (
	"context"

	"github.com/pkg/errors"
)

// ClientRPC represents the client side of an on-going RPC call message stream.
type ClientRPC struct {
	commonRPC

	// parentCtx is the caller context passed to NewClientRPC.
	parentCtx context.Context
}

// NewClientRPC constructs a call with the given service and method.
// Start attaches its transport; Close releases it.
func NewClientRPC(ctx context.Context, service, method string) *ClientRPC {
	// Bind the call identifiers and a child cancelable context.
	rpc := &ClientRPC{parentCtx: ctx}
	initCommonRPC(ctx, &rpc.commonRPC)
	rpc.service = service
	rpc.method = method
	return rpc
}

// Start attaches one writer and sends CallStart without holding the state lock.
func (r *ClientRPC) Start(writer PacketWriter, writeFirstMsg bool, firstMsg []byte) error {
	if !writeFirstMsg {
		firstMsg = nil
	}
	var msg SizedMessage
	if writeFirstMsg && len(firstMsg) > 0 {
		raw := RawMessage{data: firstMsg}
		msg = &raw
	}
	return r.startCall(writer, writeFirstMsg, msg, firstMsg)
}

// startMessage attaches one writer and encodes CallStart directly from firstMsg.
func (r *ClientRPC) startMessage(writer PacketWriter, writeFirstMsg bool, firstMsg Message) error {
	if !writeFirstMsg {
		firstMsg = nil
	}
	return r.startCall(writer, writeFirstMsg, firstMsg, nil)
}

// startCall validates identifiers, publishes writer, watches cancellation, and sends CallStart.
func (r *ClientRPC) startCall(
	writer PacketWriter,
	writeFirstMsg bool,
	firstMsg SizedMessage,
	rawFirstMsg []byte,
) error {
	// Validate the writer and call identifiers before transferring ownership.
	if writer == nil {
		return ErrNilWriter
	}
	if len(r.method) == 0 {
		return ErrEmptyMethodID
	}
	if len(r.service) == 0 {
		return ErrEmptyServiceID
	}

	// Publish the writer before transport callbacks can deliver a response.
	locked := r.bcast.Lock()
	if r.writer != nil {
		locked.Unlock()
		return ErrCompleted
	}
	r.setWriterLocked(writer)
	locked.Broadcast()
	locked.Unlock()

	// Watch a cancelable parent context so cancellation closes the transport
	// during Start and any later blocked write without leaking on Background.
	if r.parentCtx != nil && r.parentCtx.Done() != nil {
		stop := context.AfterFunc(r.parentCtx, r.Close)
		locked = r.bcast.Lock()
		if r.writerClosed {
			locked.Unlock()
			stop()
		} else {
			r.stopCtxWatch = stop
			locked.Unlock()
		}
	}

	// Abort before writing if the call context is already canceled.
	if err := r.ctx.Err(); err != nil {
		r.Close()
		return err
	}

	// Encode CallStart directly into the transport buffer when supported.
	var firstMsgSize int
	if writeFirstMsg && firstMsg != nil {
		firstMsgSize = firstMsg.SizeVT()
	}
	dataIsZero := writeFirstMsg && firstMsgSize == 0
	if err := writeCallStart(writer, r.service, r.method, firstMsg, firstMsgSize, rawFirstMsg, dataIsZero); err != nil {
		r.Close()
		return err
	}
	return nil
}

// writeCallStart encodes and writes a CallStart packet using zero-copy framing when supported.
func writeCallStart(
	writer PacketWriter,
	service, method string,
	firstMsg SizedMessage,
	firstMsgSize int,
	rawFirstMsg []byte,
	dataIsZero bool,
) error {
	// Fast path for PacketReadWriter avoids intermediate Packet and payload slices.
	if prw, ok := writer.(*PacketReadWriter); ok {
		return prw.writeCallStartMessage(service, method, firstMsg, firstMsgSize, dataIsZero)
	}

	// Direct message writers still avoid marshaling firstMsg into a separate slice.
	if pmw, ok := writer.(PacketMessageWriter); ok {
		pkt := newCallStartMessage(service, method, firstMsg, firstMsgSize, dataIsZero)
		return pmw.WritePacketMessage(&pkt)
	}

	// Fall back to constructing a Packet for plain PacketWriter implementations.
	data := rawFirstMsg
	if data == nil && firstMsgSize > 0 {
		buf := make([]byte, firstMsgSize)
		n, err := firstMsg.MarshalToSizedBufferVT(buf)
		if err != nil {
			return err
		}
		if n != firstMsgSize {
			return errNestedBufferSize
		}
		data = buf
	}
	return writer.WritePacket(NewCallStartPacket(service, method, data, dataIsZero))
}

// HandlePacketData handles an incoming unparsed message packet.
func (r *ClientRPC) HandlePacketData(data []byte) error {
	// Decode the common single-field CallData case directly on the stack.
	if handled, err := r.handleCallDataWire(data); handled {
		return err
	}

	// Decode other packet kinds into a stack-local Packet.
	var pkt Packet
	if err := pkt.UnmarshalVT(data); err != nil {
		return err
	}
	return r.HandlePacket(&pkt)
}

// HandleStreamClose handles the stream closing optionally w/ an error.
func (r *ClientRPC) HandleStreamClose(closeErr error) {
	r.commonRPC.HandleStreamClose(closeErr)
}

// HandlePacket handles an incoming parsed message packet.
func (r *ClientRPC) HandlePacket(msg *Packet) error {
	if err := msg.Validate(); err != nil {
		return err
	}

	switch b := msg.GetBody().(type) {
	case *Packet_CallStart:
		return r.HandleCallStart(b.CallStart)
	case *Packet_CallData:
		return r.HandleCallData(b.CallData)
	case *Packet_CallCancel:
		if b.CallCancel {
			return r.HandleCallCancel()
		}
		return nil
	default:
		return nil
	}
}

// HandleCallStart handles the call start packet.
func (r *ClientRPC) HandleCallStart(pkt *CallStart) error {
	return errors.Wrap(ErrUnrecognizedPacket, "call start packet unexpected")
}

// Close releases any resources held by the ClientRPC.
func (r *ClientRPC) Close() {
	// Settle the call before releasing a transport that can call back into it.
	locked := r.bcast.Lock()
	writer, stopWatch := r.closeLocked(&locked)
	locked.Unlock()
	if stopWatch != nil {
		stopWatch()
	}

	// Closing the transport interrupts pending writes; sending cancellation first
	// could itself block forever behind a peer that stopped reading.
	if writer != nil {
		_ = writer.Close()
	}
}
