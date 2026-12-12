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
	// rw is the io.ReadWriterCloser
	rw io.ReadWriteCloser
	// writeMtx is the write mutex
	writeMtx sync.Mutex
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

	// Frame the packet behind its little-endian length prefix.
	writeBuf := getFrameBuffer(4 + msgSize)
	defer putFrameBuffer(writeBuf)
	data := writeBuf.data
	binary.LittleEndian.PutUint32(data, uint32(msgSize)) //nolint:gosec

	// Marshal the packet into the frame.
	_, err := p.MarshalToSizedBufferVT(data[4:])
	if err != nil {
		return err
	}

	// Write the whole frame, tolerating short writes.
	var written, n int
	for written < len(data) {
		n, err = r.rw.Write(data[written:])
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

	// Read each length-prefixed frame directly into a pooled buffer and emit it.
	var lenBuf [4]byte
	for {
		// Read the 4-byte little-endian length prefix.
		n, err := io.ReadFull(br, lenBuf[:])
		if err != nil {
			if err == io.EOF || (n == 0 && err == context.Canceled) {
				return nil
			}
			if err == context.Canceled {
				return io.ErrUnexpectedEOF
			}
			return err
		}

		// Validate the declared packet length before allocating or reading.
		currLen := binary.LittleEndian.Uint32(lenBuf[:])
		if currLen == 0 {
			return errors.New("unexpected zero len prefix")
		}
		if currLen > uint32(maxMessageSize) {
			return errors.Wrapf(ErrMessageTooLarge, "size %v greater than maximum %v", currLen, maxMessageSize)
		}

		// Read the full packet body into a sized buffer and invoke the handler.
		frameBuf := getFrameBuffer(int(currLen))
		_, err = io.ReadFull(br, frameBuf.data)
		if err != nil {
			putFrameBuffer(frameBuf)
			if err == io.EOF || err == context.Canceled {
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
