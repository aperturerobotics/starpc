package integration

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/aperturerobotics/protobuf-go-lite/types/known/emptypb"
	"github.com/aperturerobotics/starpc/echo"
	"github.com/aperturerobotics/starpc/srpc"
)

// bloodPipeEnv names the variable that holds the path of the program built with
// blood build echo.main in blood/. Without it these tests are skipped.
const bloodPipeEnv = "STARPC_BLOOD_PIPE"

// startBloodPipe starts the Blood program, which carries one call on the
// returned pipe. It fails the test unless the process exits cleanly.
func startBloodPipe(t *testing.T, args ...string) *processPipe {
	// Locate the program.
	t.Helper()
	binary := os.Getenv(bloodPipeEnv)
	if binary == "" {
		t.Skip("set " + bloodPipeEnv + " to the compiled Blood pipe program")
	}

	// Limit how long it may run.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, binary, args...) //nolint:gosec // the caller names the program
	cmd.Stderr = os.Stderr

	// Attach both pipes before starting it.
	input, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	output, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}

	// End its input and wait for it when the test finishes.
	pipe := &processPipe{input: input, output: output}
	t.Cleanup(func() {
		_ = input.Close()
		if err := cmd.Wait(); err != nil {
			t.Errorf("Blood process: %v", err)
		}
	})
	return pipe
}

// newBloodClient returns a Go client whose one call reaches a Blood server.
func newBloodClient(t *testing.T) echo.SRPCEchoerClient {
	t.Helper()
	pipe := startBloodPipe(t)
	return echo.NewSRPCEchoerClient(srpc.NewClient(func(_ context.Context, handler srpc.PacketDataHandler, closed srpc.CloseHandler) (srpc.PacketWriter, error) {
		transport := srpc.NewPacketReadWriter(pipe)
		go transport.ReadPump(handler, closed)
		return transport, nil
	}))
}

// TestGoClientBloodServer checks each shape of call from Go to Blood.
func TestGoClientBloodServer(t *testing.T) {
	t.Run("unary", func(t *testing.T) {
		for _, body := range []string{"", "hello", strings.Repeat("x", 100_000)} {
			reply, err := newBloodClient(t).Echo(t.Context(), &echo.EchoMsg{Body: body})
			if err != nil {
				t.Fatal(err)
			}
			if reply.GetBody() != body {
				t.Fatalf("reply of %d bytes, want %d", len(reply.GetBody()), len(body))
			}
		}
	})

	t.Run("empty message type", func(t *testing.T) {
		if _, err := newBloodClient(t).DoNothing(t.Context(), &emptypb.Empty{}); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("server stream", func(t *testing.T) {
		stream, err := newBloodClient(t).EchoServerStream(t.Context(), &echo.EchoMsg{Body: "again"})
		if err != nil {
			t.Fatal(err)
		}
		for range 5 {
			reply, err := stream.Recv()
			if err != nil {
				t.Fatal(err)
			}
			if reply.GetBody() != "again" {
				t.Fatalf("reply %q", reply.GetBody())
			}
		}
		if _, err := stream.Recv(); err != io.EOF {
			t.Fatalf("completion returned %v", err)
		}
	})

	t.Run("client stream", func(t *testing.T) {
		stream, err := newBloodClient(t).EchoClientStream(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if err := stream.Send(&echo.EchoMsg{Body: "upload"}); err != nil {
			t.Fatal(err)
		}
		reply, err := stream.CloseAndRecv()
		if err != nil {
			t.Fatal(err)
		}
		if reply.GetBody() != "upload" {
			t.Fatalf("reply %q", reply.GetBody())
		}
	})

	t.Run("bidirectional stream", func(t *testing.T) {
		// Read the greeting, then alternate requests and responses.
		stream, err := newBloodClient(t).EchoBidiStream(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		for i, want := range []string{"hello from server", "one", "two"} {
			if i != 0 {
				if err := stream.Send(&echo.EchoMsg{Body: want}); err != nil {
					t.Fatal(err)
				}
			}
			reply, err := stream.Recv()
			if err != nil {
				t.Fatal(err)
			}
			if reply.GetBody() != want {
				t.Fatalf("reply %q, want %q", reply.GetBody(), want)
			}
		}

		// The server completes after the client does.
		if err := stream.CloseSend(); err != nil {
			t.Fatal(err)
		}
		if _, err := stream.Recv(); err != io.EOF {
			t.Fatalf("completion returned %v", err)
		}
	})
}

// TestGoClientBloodServerFailures checks how a failed or canceled call ends.
func TestGoClientBloodServerFailures(t *testing.T) {
	t.Run("handler error", func(t *testing.T) {
		// An empty request makes the method fail after its greeting.
		stream, err := newBloodClient(t).EchoBidiStream(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if err := stream.Send(&echo.EchoMsg{}); err != nil {
			t.Fatal(err)
		}
		if _, err := stream.Recv(); err != nil {
			t.Fatal(err)
		}
		if _, err := stream.Recv(); err == nil || err.Error() != "got message with empty body" {
			t.Fatalf("error %v", err)
		}
	})

	t.Run("cancel", func(t *testing.T) {
		// The process exits only if the cancellation ends the method.
		stream, err := newBloodClient(t).EchoBidiStream(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := stream.Recv(); err != nil {
			t.Fatal(err)
		}
		if err := stream.Close(); err != nil && !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	})
}

// TestBloodClientGoServer checks each shape of call from Blood to Go. The
// process checks the responses and reports them with its exit status.
func TestBloodClientGoServer(t *testing.T) {
	for _, method := range []string{"Echo", "EchoServerStream", "EchoClientStream", "EchoBidiStream", "DoNothing"} {
		t.Run(method, func(t *testing.T) {
			mux := srpc.NewMux()
			if err := echo.NewEchoServer(nil).Register(mux); err != nil {
				t.Fatal(err)
			}
			srpc.NewServer(mux).HandleStream(t.Context(), startBloodPipe(t, "client", method))
		})
	}
}
