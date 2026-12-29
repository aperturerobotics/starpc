package srpc

import (
	"context"

	"github.com/pkg/errors"
)

// Client implements a SRPC client which can initiate RPC streams.
type Client interface {
	// ExecCall executes a request/reply RPC with the remote.
	ExecCall(ctx context.Context, service, method string, in, out Message) error

	// NewStream starts a streaming RPC with the remote & returns the stream.
	// firstMsg is optional.
	NewStream(ctx context.Context, service, method string, firstMsg Message) (Stream, error)
}

// OpenStreamFunc opens a stream with a remote.
// msgHandler must not be called concurrently.
type OpenStreamFunc = func(
	ctx context.Context,
	msgHandler PacketDataHandler,
	closeHandler CloseHandler,
) (PacketWriter, error)

// client implements Client with a transport.
type client struct {
	// openStream opens a new stream.
	openStream OpenStreamFunc
}

// NewClient constructs a client with a OpenStreamFunc.
func NewClient(openStream OpenStreamFunc) Client {
	return &client{
		openStream: openStream,
	}
}

// ExecCall executes a request/reply RPC with the remote.
func (c *client) ExecCall(ctx context.Context, service, method string, in, out Message) error {
	// Open a stream and send CallStart with the request encoded in place.
	clientRPC := NewClientRPC(ctx, service, method)
	defer clientRPC.Close()

	// Open the underlying packet stream and transmit CallStart.
	writer, err := c.openStream(ctx, clientRPC.HandlePacketData, clientRPC.HandleStreamClose)
	if err != nil {
		return err
	}
	if err := clientRPC.startMessage(writer, true, in); err != nil {
		_ = writer.Close()
		return err
	}

	// Read the single response payload and unmarshal it into out.
	msg, err := clientRPC.ReadOne()
	if err != nil {
		return err
	}
	if err := out.UnmarshalVT(msg); err != nil {
		return errors.Wrap(ErrInvalidMessage, err.Error())
	}

	return nil
}

// NewStream starts a streaming RPC with the remote & returns the stream.
// firstMsg is optional.
func (c *client) NewStream(ctx context.Context, service, method string, firstMsg Message) (Stream, error) {
	// Open a stream and send CallStart with the optional first message in place.
	clientRPC := NewClientRPC(ctx, service, method)
	writer, err := c.openStream(ctx, clientRPC.HandlePacketData, clientRPC.HandleStreamClose)
	if err != nil {
		clientRPC.Close()
		return nil, err
	}

	// Send CallStart before handing the stream back to the caller.
	if err := clientRPC.startMessage(writer, firstMsg != nil, firstMsg); err != nil {
		clientRPC.Close()
		_ = writer.Close()
		return nil, err
	}

	// Expose the stream's own context so remote cancel or Close cancels it.
	return NewMsgStream(clientRPC.Context(), clientRPC, clientRPC.Close), nil
}

// _ is a type assertion
var _ Client = (*client)(nil)
