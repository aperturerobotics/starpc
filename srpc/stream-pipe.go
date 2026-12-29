package srpc

import (
	"context"
	"io"
	"sync"

	"github.com/aperturerobotics/starpc/internal/contextutil"
)

// pipeStream implements an in-memory stream.
// intended for testing
type pipeStream struct {
	ctx       context.Context
	ctxCancel context.CancelFunc
	// other is the other end of the stream.
	other *pipeStream
	// sendMtx guards sendClosed and serializes sends with closing other.dataCh.
	sendMtx sync.Mutex
	// sendClosed tracks whether other.dataCh has been closed by this side.
	sendClosed bool
	// dataCh is the data channel.
	dataCh chan []byte
}

// NewPipeStream constructs a new in-memory stream.
func NewPipeStream(ctx context.Context) (Stream, Stream) {
	// Pair two buffered pipeStream endpoints with child contexts.
	s1 := &pipeStream{dataCh: make(chan []byte, 5)}
	s1.ctx, s1.ctxCancel = contextutil.WithCancel(ctx)
	s2 := &pipeStream{other: s1, dataCh: make(chan []byte, 5)}
	s2.ctx, s2.ctxCancel = contextutil.WithCancel(ctx)
	s1.other = s2
	return s1, s2
}

// Context is canceled when the Stream is no longer valid.
func (p *pipeStream) Context() context.Context {
	return p.ctx
}

// MsgSend sends the message to the remote.
func (p *pipeStream) MsgSend(msg Message) error {
	// Marshal before acquiring sendMtx so encoding errors do not block close.
	data, err := msg.MarshalVT()
	if err != nil {
		return err
	}

	// Guard against sending on a closed channel when racing CloseSend or Close.
	p.sendMtx.Lock()
	defer p.sendMtx.Unlock()
	if p.sendClosed {
		return ErrCompleted
	}
	select {
	case <-p.ctx.Done():
		return context.Canceled
	case <-p.other.ctx.Done():
		return context.Canceled
	case p.other.dataCh <- data:
		return nil
	}
}

// MsgRecv receives an incoming message from the remote.
// Parses the message into the object at msg.
func (p *pipeStream) MsgRecv(msg Message) error {
	select {
	case <-p.ctx.Done():
		return context.Canceled
	case data, ok := <-p.dataCh:
		if !ok {
			return io.EOF
		}
		return msg.UnmarshalVT(data)
	}
}

// CloseSend signals to the remote that we will no longer send any messages.
func (p *pipeStream) CloseSend() error {
	p.closeRemote()
	return nil
}

// Close closes the stream.
func (p *pipeStream) Close() error {
	p.ctxCancel()
	p.closeRemote()
	return nil
}

// closeRemote closes the remote data channel once.
func (p *pipeStream) closeRemote() {
	// Cancel before waiting on sendMtx so a blocked MsgSend unblocks immediately.
	p.sendMtx.Lock()
	defer p.sendMtx.Unlock()
	if p.sendClosed {
		return
	}
	p.sendClosed = true
	close(p.other.dataCh)
}

// _ is a type assertion
var _ Stream = (*pipeStream)(nil)
