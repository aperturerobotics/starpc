package srpc

import (
	"bytes"
	"context"
	"io"
	"testing"
)

// benchEchoHandler implements Handler for benchmarking Mux and RPC dispatch.
type benchEchoHandler struct {
	serviceID string
	methodIDs []string
}

// GetServiceID returns the benchmark service identifier.
func (h *benchEchoHandler) GetServiceID() string {
	return h.serviceID
}

// GetMethodIDs returns the benchmark method identifiers.
func (h *benchEchoHandler) GetMethodIDs() []string {
	return h.methodIDs
}

// InvokeMethod handles unary and streaming echo requests for benchmarks.
func (h *benchEchoHandler) InvokeMethod(_, methodID string, strm Stream) (bool, error) {
	switch methodID {
	case "Echo":
		var msg RawMessage
		if err := strm.MsgRecv(&msg); err != nil {
			return true, err
		}
		return true, strm.MsgSend(&msg)
	case "Bidi":
		var msg RawMessage
		for {
			if err := strm.MsgRecv(&msg); err != nil {
				if err == io.EOF {
					return true, nil
				}
				return true, err
			}
			if err := strm.MsgSend(&msg); err != nil {
				return true, err
			}
		}
	default:
		return false, nil
	}
}

// BenchmarkPacketReadWriterSmallFrames measures small and medium frame I/O.
func BenchmarkPacketReadWriterSmallFrames(b *testing.B) {
	for _, tc := range []struct {
		name string
		size int
	}{
		{name: "64B", size: 64},
		{name: "4K", size: 4 * 1024},
	} {
		// Encode one framed packet for the read benchmark.
		payload := bytes.Repeat([]byte("a"), tc.size)
		pkt := NewCallDataPacket(payload, false, false, nil)
		rwc := &chunkedReadWriteCloser{maxWrite: tc.size + 1024}
		if err := NewPacketReadWriter(rwc).WritePacket(pkt); err != nil {
			b.Fatal(err)
		}
		frame := append([]byte(nil), rwc.Bytes()...)

		// Repeat frames so a single ReadToHandler loop amortizes reader setup.
		const framesPerLoop = 64
		multiFrame := bytes.Repeat(frame, framesPerLoop)

		b.Run("write-"+tc.name, func(b *testing.B) {
			prw := NewPacketReadWriter(&sliceReadWriteCloser{})
			b.ReportAllocs()
			for b.Loop() {
				if err := prw.WritePacket(pkt); err != nil {
					b.Fatal(err)
				}
			}
		})

		b.Run("read-"+tc.name, func(b *testing.B) {
			var src sliceReadWriteCloser
			prw := NewPacketReadWriter(&src)
			b.ReportAllocs()
			for b.Loop() {
				src.data = multiFrame
				src.off = 0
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
}

// BenchmarkMsgStreamSend measures MsgStream.MsgSend through PacketReadWriter.
func BenchmarkMsgStreamSend(b *testing.B) {
	for _, tc := range []struct {
		name string
		size int
	}{
		{name: "64B", size: 64},
		{name: "4K", size: 4 * 1024},
		{name: "256K", size: 256 * 1024},
	} {
		b.Run(tc.name, func(b *testing.B) {
			ctx := context.Background()
			rpc := NewServerRPC(ctx, nil, NewPacketReadWriter(discardReadWriteCloser{}))
			strm := NewMsgStream(ctx, rpc, nil)
			msg := NewRawMessage(bytes.Repeat([]byte("b"), tc.size), false)
			b.ReportAllocs()
			for b.Loop() {
				if err := strm.MsgSend(msg); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// BenchmarkMuxDispatch measures service/method lookup and query operations.
func BenchmarkMuxDispatch(b *testing.B) {
	// Register a handler with several methods to reflect real service tables.
	m := NewMux()
	h := &benchEchoHandler{
		serviceID: "bench.Echoer",
		methodIDs: []string{"M1", "M2", "M3", "M4", "M5", "M6", "M7", "Echo"},
	}
	if err := m.Register(h); err != nil {
		b.Fatal(err)
	}

	b.Run("HasServiceMethod", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if !m.HasServiceMethod("bench.Echoer", "Echo") {
				b.Fatal("missing method")
			}
		}
	})

	b.Run("HasService", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if !m.HasService("bench.Echoer") {
				b.Fatal("missing service")
			}
		}
	})
}

// BenchmarkExecCall measures unary RPC calls over in-memory pipes.
func BenchmarkExecCall(b *testing.B) {
	m := NewMux()
	h := &benchEchoHandler{serviceID: "bench.Echoer", methodIDs: []string{"Echo"}}
	if err := m.Register(h); err != nil {
		b.Fatal(err)
	}
	client := NewClient(NewServerPipe(NewServer(m)))
	ctx := context.Background()

	for _, tc := range []struct {
		name string
		size int
	}{
		{name: "64B", size: 64},
		{name: "4K", size: 4 * 1024},
	} {
		b.Run(tc.name, func(b *testing.B) {
			req := NewRawMessage(bytes.Repeat([]byte("c"), tc.size), false)
			var resp RawMessage
			b.ReportAllocs()
			for b.Loop() {
				resp.Clear()
				if err := client.ExecCall(ctx, "bench.Echoer", "Echo", req, &resp); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// BenchmarkBidiStreamPingPong measures steady-state streaming round-trips.
func BenchmarkBidiStreamPingPong(b *testing.B) {
	m := NewMux()
	h := &benchEchoHandler{serviceID: "bench.Echoer", methodIDs: []string{"Bidi"}}
	if err := m.Register(h); err != nil {
		b.Fatal(err)
	}
	client := NewClient(NewServerPipe(NewServer(m)))

	for _, tc := range []struct {
		name string
		size int
	}{
		{name: "64B", size: 64},
		{name: "4K", size: 4 * 1024},
	} {
		b.Run(tc.name, func(b *testing.B) {
			strm, err := client.NewStream(context.Background(), "bench.Echoer", "Bidi", nil)
			if err != nil {
				b.Fatal(err)
			}
			defer func() { _ = strm.Close() }()

			req := NewRawMessage(bytes.Repeat([]byte("d"), tc.size), false)
			var resp RawMessage
			b.ReportAllocs()
			for b.Loop() {
				if err := strm.MsgSend(req); err != nil {
					b.Fatal(err)
				}
				resp.Clear()
				if err := strm.MsgRecv(&resp); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
