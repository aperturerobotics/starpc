package srpc

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"testing"
)

type chunkedReadWriteCloser struct {
	bytes.Buffer
	maxWrite int
}

func (c *chunkedReadWriteCloser) Read([]byte) (int, error) {
	return 0, io.EOF
}

func (c *chunkedReadWriteCloser) Write(p []byte) (int, error) {
	if len(p) > c.maxWrite {
		p = p[:c.maxWrite]
	}
	return c.Buffer.Write(p)
}

func (c *chunkedReadWriteCloser) Close() error {
	return nil
}

func TestPacketReadWriterWritePacketHandlesShortWrites(t *testing.T) {
	pkt := NewCallDataPacket([]byte("packet payload"), false, true, nil)
	size := pkt.SizeVT()
	want := make([]byte, 4+size)
	binary.LittleEndian.PutUint32(want, uint32(size)) //nolint:gosec
	if _, err := pkt.MarshalToSizedBufferVT(want[4:]); err != nil {
		t.Fatal(err)
	}

	rwc := &chunkedReadWriteCloser{maxWrite: 3}
	if err := NewPacketReadWriter(rwc).WritePacket(pkt); err != nil {
		t.Fatal(err)
	}
	if got := rwc.Bytes(); !bytes.Equal(got, want) {
		t.Fatalf("written packet mismatch:\ngot  %x\nwant %x", got, want)
	}
}

// TestPacketReadWriterRejectsLargePacket checks that an oversized packet
// returns ErrMessageTooLarge without writing any byte to the stream.
func TestPacketReadWriterRejectsLargePacket(t *testing.T) {
	// Write a packet one payload past the limit.
	pkt := NewCallDataPacket(make([]byte, maxMessageSize), false, true, nil)
	rwc := &chunkedReadWriteCloser{maxWrite: maxMessageSize * 2}
	if err := NewPacketReadWriter(rwc).WritePacket(pkt); !errors.Is(err, ErrMessageTooLarge) {
		t.Fatalf("WritePacket = %v, want ErrMessageTooLarge", err)
	}

	// Nothing reached the stream, so it stays usable.
	if n := rwc.Len(); n != 0 {
		t.Fatalf("wrote %d bytes of a rejected packet", n)
	}
}

func TestPacketUnmarshalCopiesByteFields(t *testing.T) {
	want := []byte("stable data")
	srcPkt := NewCallDataPacket(want, false, true, nil)
	data, err := srcPkt.MarshalVT()
	if err != nil {
		t.Fatal(err)
	}

	var pkt Packet
	if err := pkt.UnmarshalVT(data); err != nil {
		t.Fatal(err)
	}
	for i := range data {
		data[i] = 0xff
	}

	got := pkt.GetCallData().GetData()
	if !bytes.Equal(got, want) {
		t.Fatalf("unmarshal retained source bytes: got %q want %q", got, want)
	}
}

type sliceReadWriteCloser struct {
	data []byte
	off  int
}

func (s *sliceReadWriteCloser) Read(p []byte) (int, error) {
	if s.off >= len(s.data) {
		return 0, io.EOF
	}
	n := copy(p, s.data[s.off:])
	s.off += n
	return n, nil
}

func (s *sliceReadWriteCloser) Write(p []byte) (int, error) {
	return len(p), nil
}

func (s *sliceReadWriteCloser) Close() error {
	return nil
}

// BenchmarkPacketReadWriterLargeFrames measures write + read framing of 256 KiB
// packets across fresh PacketReadWriter instances, matching per-RPC streams.
func BenchmarkPacketReadWriterLargeFrames(b *testing.B) {
	// Encode one 256 KiB packet frame once for the read side.
	payload := make([]byte, 256*1024)
	pkt := NewCallDataPacket(payload, false, true, nil)
	var wire bytes.Buffer
	rwc := &chunkedReadWriteCloser{maxWrite: len(payload) + 1024}
	if err := NewPacketReadWriter(rwc).WritePacket(pkt); err != nil {
		b.Fatal(err)
	}
	wire.Write(rwc.Bytes())
	wireBytes := wire.Bytes()

	// Benchmark write and read over fresh PacketReadWriters.
	b.Run("write-256k", func(b *testing.B) {
		sink := &sliceReadWriteCloser{}
		prw := NewPacketReadWriter(sink)
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			if err := prw.WritePacket(pkt); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("read-256k", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			src := &sliceReadWriteCloser{data: wireBytes}
			prw := NewPacketReadWriter(src)
			if err := prw.ReadToHandler(func(data []byte) error {
				if len(data) == 0 {
					b.Fatal("empty packet")
				}
				return nil
			}); err != nil {
				b.Fatal(err)
			}
		}
	})
}
