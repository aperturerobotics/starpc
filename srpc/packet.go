// Package srpc implements Protobuf services over any transport that opens
// bidirectional packet streams: unary, server-streaming, client-streaming and
// bidirectional calls are all one stream each.
//
// A call is one stream of Packets. The client opens the stream with an
// OpenStreamFunc and sends CallStart, which names the service and method and may
// carry the first message; DataIsZero marks an empty message as present. Both
// sides then send CallData. Complete ends the sender's half of the call and the
// other half stays open, so a client can finish sending and still read the
// response. A non-empty Error or a nonzero ErrorCode fails the call and implies
// Complete; ErrorCode keeps an error's identity, such as a forwarded
// transport's reset or close before completion, or a sentinel an application
// registers with RegisterErrorCode. CallCancel cancels the
// call, and the server also sends it when its handler returns
// context.Canceled, so cancellation keeps its identity across the wire. Data
// after a side completed is ErrCompleted; a repeated completion is ignored.
//
// Over a byte stream, PacketReadWriter frames each Packet with a little-endian
// uint32 length prefix and refuses to write or read one larger than 10 MB. A
// muxed connection gives each call its own Yamux stream. A Server's Mux finds
// the Handler for the service ID and answers ErrUnimplemented for an unknown
// method.
//
// The Go, TypeScript, Rust, C++ and Python implementations share this wire
// format; integration/cross-language/run.bash runs 21 server and client pairs
// across them.
package srpc

import protobuf_go_lite "github.com/aperturerobotics/protobuf-go-lite"

// callDataWireTag is the protobuf field-2, length-delimited tag byte for Packet.call_data.
const callDataWireTag = (2 << 3) | 2

// rawPacketMessage is a pre-encoded Packet wire payload that implements SizedMessage.
type rawPacketMessage []byte

// SizeVT returns the encoded packet byte length.
func (m rawPacketMessage) SizeVT() int {
	return len(m)
}

// MarshalToSizedBufferVT copies the pre-encoded packet bytes to the end of dAtA.
func (m rawPacketMessage) MarshalToSizedBufferVT(dAtA []byte) (int, error) {
	if len(dAtA) < len(m) {
		return 0, errNestedBufferSize
	}
	copy(dAtA[len(dAtA)-len(m):], m)
	return len(m), nil
}

// Pre-encoded wire representations for fixed control packets.
var (
	// callCancelWirePacket encodes Packet{Body: &Packet_CallCancel{CallCancel: true}}.
	callCancelWirePacket = rawPacketMessage{0x18, 0x01}
	// callDataCompleteWirePacket encodes Packet{Body: &Packet_CallData{CallData: &CallData{Complete: true}}}.
	callDataCompleteWirePacket = rawPacketMessage{0x12, 0x02, 0x18, 0x01}
	// callDataZeroWirePacket encodes Packet{Body: &Packet_CallData{CallData: &CallData{DataIsZero: true}}}.
	callDataZeroWirePacket = rawPacketMessage{0x12, 0x02, 0x10, 0x01}
)

// callDataMessage encodes Packet{CallData{Data: msg}} directly into a buffer
// without allocating intermediate NestedMessage wrappers.
type callDataMessage struct {
	msg          SizedMessage
	msgSize      int
	callDataSize int
	packetSize   int
}

// newCallDataMessage builds a callDataMessage for a non-empty payload.
func newCallDataMessage(msg SizedMessage, msgSize int) callDataMessage {
	callDataSize := 1 + protobuf_go_lite.SizeOfVarint(uint64(msgSize)) + msgSize         //nolint:gosec
	packetSize := 1 + protobuf_go_lite.SizeOfVarint(uint64(callDataSize)) + callDataSize //nolint:gosec
	return callDataMessage{
		msg:          msg,
		msgSize:      msgSize,
		callDataSize: callDataSize,
		packetSize:   packetSize,
	}
}

// SizeVT returns the encoded Packet size.
func (m *callDataMessage) SizeVT() int {
	return m.packetSize
}

// MarshalToSizedBufferVT encodes Packet{CallData{Data: msg}} to the end of dAtA.
func (m *callDataMessage) MarshalToSizedBufferVT(dAtA []byte) (int, error) {
	// Verify destination capacity before marshaling backwards from the end.
	i := len(dAtA)
	if i < m.packetSize {
		return 0, errNestedBufferSize
	}

	// Marshal the inner payload directly into the trailing slice.
	written, err := m.msg.MarshalToSizedBufferVT(dAtA[i-m.msgSize : i])
	if err != nil {
		return 0, err
	}
	if written != m.msgSize {
		return 0, errNestedBufferSize
	}
	i -= written

	// Prefix CallData.data and Packet.call_data length-delimited headers.
	i = protobuf_go_lite.EncodeVarint(dAtA, i, uint64(m.msgSize)) //nolint:gosec
	i--
	dAtA[i] = 0x0a
	i = protobuf_go_lite.EncodeVarint(dAtA, i, uint64(m.callDataSize)) //nolint:gosec
	i--
	dAtA[i] = 0x12
	return len(dAtA) - i, nil
}

// callStartMessage encodes Packet{CallStart{...}} directly into a buffer
// without marshaling the optional first message into an intermediate slice.
type callStartMessage struct {
	service       string
	method        string
	firstMsg      SizedMessage
	firstMsgSize  int
	dataIsZero    bool
	callStartSize int
	packetSize    int
}

// newCallStartMessage builds a callStartMessage for a validated CallStart.
func newCallStartMessage(
	service, method string,
	firstMsg SizedMessage,
	firstMsgSize int,
	dataIsZero bool,
) callStartMessage {
	// Sum the CallStart fields to match generated CallStart.SizeVT.
	callStartSize := protobuf_go_lite.SizeStringNonEmpty(1, service) +
		protobuf_go_lite.SizeStringNonEmpty(1, method)
	if firstMsgSize > 0 {
		callStartSize += 1 + protobuf_go_lite.SizeOfVarint(uint64(firstMsgSize)) + firstMsgSize //nolint:gosec
	}
	if dataIsZero {
		callStartSize += 2
	}
	packetSize := 1 + protobuf_go_lite.SizeOfVarint(uint64(callStartSize)) + callStartSize //nolint:gosec
	return callStartMessage{
		service:       service,
		method:        method,
		firstMsg:      firstMsg,
		firstMsgSize:  firstMsgSize,
		dataIsZero:    dataIsZero,
		callStartSize: callStartSize,
		packetSize:    packetSize,
	}
}

// SizeVT returns the encoded Packet size.
func (m *callStartMessage) SizeVT() int {
	return m.packetSize
}

// MarshalToSizedBufferVT encodes Packet{CallStart{...}} to the end of dAtA.
func (m *callStartMessage) MarshalToSizedBufferVT(dAtA []byte) (int, error) {
	// Verify destination capacity before marshaling backwards from the end.
	i := len(dAtA)
	if i < m.packetSize {
		return 0, errNestedBufferSize
	}

	// Encode optional zero-data flag and first message payload.
	if m.dataIsZero {
		i--
		dAtA[i] = 1
		i--
		dAtA[i] = 0x20
	}
	if m.firstMsgSize > 0 {
		written, err := m.firstMsg.MarshalToSizedBufferVT(dAtA[i-m.firstMsgSize : i])
		if err != nil {
			return 0, err
		}
		if written != m.firstMsgSize {
			return 0, errNestedBufferSize
		}
		i -= written
		i = protobuf_go_lite.EncodeVarint(dAtA, i, uint64(m.firstMsgSize)) //nolint:gosec
		i--
		dAtA[i] = 0x1a
	}

	// Encode method, service, and enclosing Packet.call_start header.
	if len(m.method) > 0 {
		i = protobuf_go_lite.EncodeString(dAtA, i, m.method)
		i--
		dAtA[i] = 0x12
	}
	if len(m.service) > 0 {
		i = protobuf_go_lite.EncodeString(dAtA, i, m.service)
		i--
		dAtA[i] = 0x0a
	}
	i = protobuf_go_lite.EncodeVarint(dAtA, i, uint64(m.callStartSize)) //nolint:gosec
	i--
	dAtA[i] = 0x0a
	return len(dAtA) - i, nil
}

// CloseHandler handles the stream closing with an optional error.
type CloseHandler = func(closeErr error)

// PacketHandler handles a packet.
//
// pkt is optional (can be nil)
// if closeErr is set, the stream is closed after pkt.
type PacketHandler = func(pkt *Packet) error

// PacketDataHandler handles a packet before it is parsed.
type PacketDataHandler = func(data []byte) error

// NewPacketDataHandler wraps a PacketHandler with a decoding step.
func NewPacketDataHandler(handler PacketHandler) PacketDataHandler {
	return func(data []byte) error {
		pkt := &Packet{}
		if err := pkt.UnmarshalVT(data); err != nil {
			return err
		}
		return handler(pkt)
	}
}

// Validate performs cursory validation of the packet.
func (p *Packet) Validate() error {
	switch b := p.GetBody().(type) {
	case *Packet_CallStart:
		return b.CallStart.Validate()
	case *Packet_CallData:
		return b.CallData.Validate()
	case *Packet_CallCancel:
		return nil
	default:
		return ErrUnrecognizedPacket
	}
}

// NewCallStartPacket constructs a new CallStart packet.
func NewCallStartPacket(service, method string, data []byte, dataIsZero bool) *Packet {
	return &Packet{Body: &Packet_CallStart{
		CallStart: &CallStart{
			RpcService: service,
			RpcMethod:  method,
			Data:       data,
			DataIsZero: dataIsZero,
		},
	}}
}

// Validate performs cursory validation of the packet.
func (p *CallStart) Validate() error {
	// Require both identifiers before a server dispatches the call.
	method := p.GetRpcMethod()
	if len(method) == 0 {
		return ErrEmptyMethodID
	}
	service := p.GetRpcService()
	if len(service) == 0 {
		return ErrEmptyServiceID
	}
	return nil
}

// NewCallDataPacket constructs a new CallData packet.
func NewCallDataPacket(data []byte, dataIsZero bool, complete bool, err error) *Packet {
	// Encode the error's identity independently of its diagnostic text.
	var errStr string
	if err != nil {
		errStr = err.Error()
	}
	var code ErrorCode
	codes := ErrorCodesOf(err)
	if len(codes) != 0 {
		code = codes[0]
	}

	// Build the schema-defined terminal packet.
	return &Packet{Body: &Packet_CallData{
		CallData: &CallData{
			Data:        data,
			DataIsZero:  dataIsZero,
			Complete:    err != nil || complete,
			Error:       errStr,
			ErrorCode:   code,
			ErrorCauses: codes[min(1, len(codes)):],
		},
	}}
}

// NewCallCancelPacket constructs a new CallCancel packet with cancel.
func NewCallCancelPacket() *Packet {
	return &Packet{Body: &Packet_CallCancel{CallCancel: true}}
}

// Validate performs cursory validation of the packet.
func (p *CallData) Validate() error {
	if len(p.GetData()) == 0 && !p.GetComplete() && len(p.GetError()) == 0 && !p.GetDataIsZero() && p.GetErrorCode() == ErrorCode_ERROR_CODE_UNKNOWN {
		return ErrEmptyPacket
	}
	return nil
}
