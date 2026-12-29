package srpc

import (
	"bufio"
	"context"
	"encoding/binary"
	"io"
	"sync"

	"github.com/pkg/errors"
)

const (
	// maxMessageSize is the max message size in bytes.
	maxMessageSize = 10_000_000
	// bufioReaderSize is the size of pooled buffered readers for PacketReadWriter.
	bufioReaderSize = 8 * 1024
	// initialUnpooledReadSize is the first chunk size when reading frames above
	// the largest pooled buffer class so truncated headers cannot force an
	// immediate multi-megabyte allocation.
	initialUnpooledReadSize = 64 * 1024
	// smallWriteBufSize is the inline frame buffer size kept on each PacketReadWriter.
	smallWriteBufSize = 256
)

// frameBufferSizes are the fixed capacities for pooled read/write frame buffers.
// Sizes above 128 KiB include header headroom so 256 KiB, 512 KiB, and 1 MiB
// payloads with SRPC framing fit without spilling into the next size class.
var frameBufferSizes = [...]int{
	4 * 1024,
	16 * 1024,
	64 * 1024,
	128 * 1024,
	264 * 1024,
	520 * 1024,
	1056 * 1024,
}

// maxPooledFrameSize is the largest frame size served from frameBufferPools.
const maxPooledFrameSize = 1056 * 1024

var (
	bufioReaderPool = sync.Pool{
		New: func() any {
			return bufio.NewReaderSize(nil, bufioReaderSize)
		},
	}
	frameBufferPools [len(frameBufferSizes)]sync.Pool
)

// frameBuffer wraps a byte slice borrowed from a size-classed pool.
type frameBuffer struct {
	// data is the active slice of length requested by the caller.
	data []byte
	// poolIdx is the index into frameBufferPools, or -1 if unpooled.
	poolIdx int
}

// PacketReadWriter reads and writes packets from a io.ReadWriter.
// Uses a LittleEndian uint32 length prefix.
type PacketReadWriter struct {
	// rw is the io.ReadWriterCloser.
	rw io.ReadWriteCloser
	// writeMtx is the write mutex.
	writeMtx sync.Mutex
	// smallWriteBuf frames small packets without touching frameBufferPools.
	smallWriteBuf [smallWriteBufSize]byte
}

// NewPacketReadWriter constructs a new read/writer.
func NewPacketReadWriter(rw io.ReadWriteCloser) *PacketReadWriter {
	return &PacketReadWriter{rw: rw}
}

// Write writes raw data to the remote.
func (r *PacketReadWriter) Write(p []byte) (n int, err error) {
	r.writeMtx.Lock()
	defer r.writeMtx.Unlock()
	return r.rw.Write(p)
}

// WritePacket writes a packet to the writer.
func (r *PacketReadWriter) WritePacket(p *Packet) error {
	return r.WritePacketMessage(p)
}

// WritePacketMessage writes an encoded Packet to the writer, marshaling it
// directly into the frame.
func (r *PacketReadWriter) WritePacketMessage(p SizedMessage) error {
	// Serialize writers so frames never interleave.
	r.writeMtx.Lock()
	defer r.writeMtx.Unlock()

	// Reject an empty or oversized packet before writing any byte.
	msgSize := p.SizeVT()
	if msgSize <= 0 {
		return errors.New("unexpected zero message size")
	}
	if msgSize > maxMessageSize {
		return errors.Wrapf(ErrMessageTooLarge, "size %v greater than maximum %v", msgSize, maxMessageSize)
	}

	// Acquire an inline or pooled frame buffer and prefix the length.
	frameLen := 4 + msgSize
	var writeBuf *frameBuffer
	var data []byte
	if frameLen <= len(r.smallWriteBuf) {
		data = r.smallWriteBuf[:frameLen]
	} else {
		writeBuf = getFrameBuffer(frameLen)
		defer putFrameBuffer(writeBuf)
		data = writeBuf.data
	}
	binary.LittleEndian.PutUint32(data, uint32(msgSize)) //nolint:gosec

	// Marshal the packet and reject size mismatches before transmitting stale bytes.
	n, err := p.MarshalToSizedBufferVT(data[4:])
	if err != nil {
		return err
	}
	if n != msgSize {
		return errNestedBufferSize
	}

	return r.writeAllLocked(data)
}

// writeRawPacket writes a pre-encoded packet body without marshaling.
func (r *PacketReadWriter) writeRawPacket(wireBytes rawPacketMessage) error {
	// Serialize writers so frames never interleave.
	r.writeMtx.Lock()
	defer r.writeMtx.Unlock()

	// Reject empty or oversized packets before writing any byte.
	msgSize := len(wireBytes)
	if msgSize <= 0 {
		return errors.New("unexpected zero message size")
	}
	if msgSize > maxMessageSize {
		return errors.Wrapf(ErrMessageTooLarge, "size %v greater than maximum %v", msgSize, maxMessageSize)
	}

	// Frame the raw bytes in the inline buffer when possible.
	frameLen := 4 + msgSize
	var writeBuf *frameBuffer
	var data []byte
	if frameLen <= len(r.smallWriteBuf) {
		data = r.smallWriteBuf[:frameLen]
	} else {
		writeBuf = getFrameBuffer(frameLen)
		defer putFrameBuffer(writeBuf)
		data = writeBuf.data
	}
	binary.LittleEndian.PutUint32(data, uint32(msgSize)) //nolint:gosec
	copy(data[4:], wireBytes)

	return r.writeAllLocked(data)
}

// writeCallDataMessage encodes Packet{CallData{Data: msg}} directly into a frame.
func (r *PacketReadWriter) writeCallDataMessage(msg SizedMessage, msgSize int) error {
	// Serialize writers so frames never interleave.
	r.writeMtx.Lock()
	defer r.writeMtx.Unlock()

	// Validate the enclosing packet size before acquiring a buffer.
	pkt := newCallDataMessage(msg, msgSize)
	if pkt.packetSize > maxMessageSize {
		return errors.Wrapf(ErrMessageTooLarge, "size %v greater than maximum %v", pkt.packetSize, maxMessageSize)
	}

	// Marshal directly into an inline or pooled frame buffer.
	frameLen := 4 + pkt.packetSize
	var writeBuf *frameBuffer
	var data []byte
	if frameLen <= len(r.smallWriteBuf) {
		data = r.smallWriteBuf[:frameLen]
	} else {
		writeBuf = getFrameBuffer(frameLen)
		defer putFrameBuffer(writeBuf)
		data = writeBuf.data
	}
	binary.LittleEndian.PutUint32(data, uint32(pkt.packetSize)) //nolint:gosec
	n, err := pkt.MarshalToSizedBufferVT(data[4:])
	if err != nil {
		return err
	}
	if n != pkt.packetSize {
		return errNestedBufferSize
	}

	return r.writeAllLocked(data)
}

// writeCallStartMessage encodes Packet{CallStart{...}} directly into a frame.
func (r *PacketReadWriter) writeCallStartMessage(
	service, method string,
	firstMsg SizedMessage,
	firstMsgSize int,
	dataIsZero bool,
) error {
	// Serialize writers so frames never interleave.
	r.writeMtx.Lock()
	defer r.writeMtx.Unlock()

	// Validate the enclosing packet size before acquiring a buffer.
	pkt := newCallStartMessage(service, method, firstMsg, firstMsgSize, dataIsZero)
	if pkt.packetSize > maxMessageSize {
		return errors.Wrapf(ErrMessageTooLarge, "size %v greater than maximum %v", pkt.packetSize, maxMessageSize)
	}

	// Marshal directly into an inline or pooled frame buffer.
	frameLen := 4 + pkt.packetSize
	var writeBuf *frameBuffer
	var data []byte
	if frameLen <= len(r.smallWriteBuf) {
		data = r.smallWriteBuf[:frameLen]
	} else {
		writeBuf = getFrameBuffer(frameLen)
		defer putFrameBuffer(writeBuf)
		data = writeBuf.data
	}
	binary.LittleEndian.PutUint32(data, uint32(pkt.packetSize)) //nolint:gosec
	n, err := pkt.MarshalToSizedBufferVT(data[4:])
	if err != nil {
		return err
	}
	if n != pkt.packetSize {
		return errNestedBufferSize
	}

	return r.writeAllLocked(data)
}

// writeAllLocked writes every byte of data to r.rw while r.writeMtx is held.
func (r *PacketReadWriter) writeAllLocked(data []byte) error {
	// Loop until the whole frame is written, tolerating short writes.
	var written int
	for written < len(data) {
		n, err := r.rw.Write(data[written:])
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
		written += n
	}
	return nil
}

// ReadPump executes the read pump in a goroutine.
//
// calls the handler when closed or returning an error
func (r *PacketReadWriter) ReadPump(cb PacketDataHandler, closed CloseHandler) {
	err := r.ReadToHandler(cb)
	// signal that the stream is now closed.
	if closed != nil {
		closed(err)
	}
}

// ReadToHandler reads data to the given handler.
// Does not handle closing the stream, use ReadPump instead.
func (r *PacketReadWriter) ReadToHandler(cb PacketDataHandler) error {
	// Borrow a buffered reader for the life of the loop.
	br := bufioReaderPool.Get().(*bufio.Reader)
	br.Reset(r.rw)
	defer func() {
		br.Reset(nil)
		bufioReaderPool.Put(br)
	}()

	// Read each length-prefixed frame and pass its bytes to the handler.
	for {
		// Peek the 4-byte little-endian length prefix without heap allocation.
		lenBytes, err := br.Peek(4)
		if err != nil {
			if len(lenBytes) == 0 && (err == io.EOF || errors.Is(err, context.Canceled)) {
				return nil
			}
			if err == io.EOF || errors.Is(err, context.Canceled) {
				return io.ErrUnexpectedEOF
			}
			return err
		}
		currLen := binary.LittleEndian.Uint32(lenBytes)
		_, _ = br.Discard(4)

		// Validate the declared packet length before allocating or reading.
		if currLen == 0 {
			return errors.New("unexpected zero len prefix")
		}
		if currLen > uint32(maxMessageSize) {
			return errors.Wrapf(ErrMessageTooLarge, "size %v greater than maximum %v", currLen, maxMessageSize)
		}

		// Deliver frames that fit in the bufio.Reader buffer without copying.
		bodyLen := int(currLen)
		if bodyLen <= bufioReaderSize {
			body, err := br.Peek(bodyLen)
			if err != nil {
				if err == io.EOF || errors.Is(err, context.Canceled) {
					return io.ErrUnexpectedEOF
				}
				return err
			}
			cbErr := cb(body[:bodyLen:bodyLen])
			_, _ = br.Discard(bodyLen)
			if cbErr != nil {
				return cbErr
			}
			continue
		}

		// Confirm at least one body byte is readable before reserving a large buffer.
		if br.Buffered() == 0 {
			if _, err := br.Peek(1); err != nil {
				if err == io.EOF || errors.Is(err, context.Canceled) {
					return io.ErrUnexpectedEOF
				}
				return err
			}
		}

		// Read unpooled multi-megabyte frames progressively to bound truncated-frame memory.
		if bodyLen > maxPooledFrameSize {
			body, err := readProgressiveFrame(br, bodyLen)
			if err != nil {
				return err
			}
			if cbErr := cb(body); cbErr != nil {
				return cbErr
			}
			continue
		}

		// Read pooled large frames directly into a size-classed buffer.
		frameBuf := getFrameBuffer(bodyLen)
		_, err = io.ReadFull(br, frameBuf.data)
		if err != nil {
			putFrameBuffer(frameBuf)
			if err == io.EOF || errors.Is(err, context.Canceled) {
				return io.ErrUnexpectedEOF
			}
			return err
		}
		cbErr := cb(frameBuf.data)
		putFrameBuffer(frameBuf)
		if cbErr != nil {
			return cbErr
		}
	}
}

// readProgressiveFrame reads bodyLen bytes in growing chunks so a truncated
// oversized header cannot force an immediate multi-megabyte allocation.
func readProgressiveFrame(br *bufio.Reader, bodyLen int) ([]byte, error) {
	// Grow the backing slice only as body bytes arrive from the stream.
	capSize := min(initialUnpooledReadSize, bodyLen)
	buf := make([]byte, capSize)
	offset := 0
	for offset < bodyLen {
		if offset == len(buf) {
			nextCap := min(len(buf)*2, bodyLen)
			next := make([]byte, nextCap)
			copy(next, buf)
			buf = next
		}
		target := min(len(buf), bodyLen)
		n, err := io.ReadFull(br, buf[offset:target])
		offset += n
		if err != nil {
			if err == io.EOF || errors.Is(err, context.Canceled) {
				return nil, io.ErrUnexpectedEOF
			}
			return nil, err
		}
	}
	return buf[:bodyLen], nil
}

// Close closes the packet rw.
func (r *PacketReadWriter) Close() error {
	return r.rw.Close()
}

// frameBufferClass returns the smallest size-class index and capacity that fits
// size, or (-1, 0) when size exceeds the largest pooled class.
func frameBufferClass(size int) (int, int) {
	for idx, capSize := range frameBufferSizes {
		if size <= capSize {
			return idx, capSize
		}
	}
	return -1, 0
}

// getFrameBuffer returns a buffer of length size from the matching size class,
// or allocates one directly when size exceeds the largest pooled class.
func getFrameBuffer(size int) *frameBuffer {
	idx, capSize := frameBufferClass(size)
	if idx < 0 {
		return &frameBuffer{data: make([]byte, size), poolIdx: -1}
	}
	if v := frameBufferPools[idx].Get(); v != nil {
		buf := v.(*frameBuffer)
		buf.data = buf.data[:size]
		return buf
	}
	return &frameBuffer{data: make([]byte, size, capSize), poolIdx: idx}
}

// putFrameBuffer returns a pooled buffer to its size class.
func putFrameBuffer(buf *frameBuffer) {
	if buf.poolIdx < 0 {
		return
	}
	buf.data = buf.data[:0]
	frameBufferPools[buf.poolIdx].Put(buf)
}

// _ is a type assertion
var _ PacketMessageWriter = (*PacketReadWriter)(nil)
