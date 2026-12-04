package srpc

import (
	"context"
	"testing"

	"github.com/pkg/errors"
)

// errTestApplication is an application sentinel registered for the tests.
var errTestApplication = errors.New("test application refusal")

// testApplicationCode is the code registered for errTestApplication.
const testApplicationCode = MinApplicationErrorCode + 7

func init() {
	RegisterErrorCode(testApplicationCode, errTestApplication)
}

// classifiedError is an outer identity wrapping an inner one, as an unknown
// outcome wraps the deadline that interrupted it.
type classifiedError struct {
	outer, inner error
}

func (e *classifiedError) Error() string        { return e.outer.Error() + ": " + e.inner.Error() }
func (e *classifiedError) Is(target error) bool { return target == e.outer }
func (e *classifiedError) Unwrap() error        { return e.inner }

// TestForwardedRemoteError preserves an error's identity across two proxy
// hops: transport loss, registered application sentinels, wrapped errors, the
// outermost of nested identities, and codes no sentinel claims. A message that
// only matches a sentinel's text gains no identity.
func TestForwardedRemoteError(t *testing.T) {
	sentinels := []error{ErrReset, ErrClosedBeforeCompletion, context.DeadlineExceeded, errTestApplication}
	for _, tc := range []struct {
		original error
		// want is the sentinel the forwarded error matches, or nil for none.
		want error
		// code is the code the forwarded error carries.
		code ErrorCode
	}{
		{ErrReset, ErrReset, ErrorCode_ERROR_CODE_RESET},
		{errors.Wrap(ErrReset, "plugin transport"), ErrReset, ErrorCode_ERROR_CODE_RESET},
		{ErrClosedBeforeCompletion, ErrClosedBeforeCompletion, ErrorCode_ERROR_CODE_CLOSED_BEFORE_COMPLETION},
		{errors.Wrap(ErrClosedBeforeCompletion, "plugin transport"), ErrClosedBeforeCompletion, ErrorCode_ERROR_CODE_CLOSED_BEFORE_COMPLETION},
		{errors.New(ErrReset.Error()), nil, ErrorCode_ERROR_CODE_UNKNOWN},
		{errors.Wrap(context.DeadlineExceeded, "commit"), context.DeadlineExceeded, ErrorCode_ERROR_CODE_DEADLINE_EXCEEDED},
		{errors.Wrap(errTestApplication, "replay"), errTestApplication, testApplicationCode},
		{&classifiedError{outer: errTestApplication, inner: context.DeadlineExceeded}, errTestApplication, testApplicationCode},
		{NewRemoteError(MinApplicationErrorCode+99, "unregistered"), nil, MinApplicationErrorCode + 99},
	} {
		t.Run(tc.original.Error(), func(t *testing.T) {
			// Forward a real failure through two server/client packet boundaries.
			remote := NewClient(func(_ context.Context, _ PacketDataHandler, closed CloseHandler) (PacketWriter, error) {
				return &callbackPacketWriter{
					write: func(*Packet) error {
						closed(tc.original)
						return nil
					},
					close: func() error { return nil },
				}, nil
			})
			for range 2 {
				remote = NewClient(NewServerPipe(NewServer(NewClientInvoker(remote))))
			}

			// Read the forwarded outcome and compare its identity and original diagnostic.
			stream, err := remote.NewStream(t.Context(), "service", "method", nil)
			if err != nil {
				t.Fatal(err)
			}
			defer stream.Close()
			err = stream.MsgRecv(NewRawMessage(nil, true))
			if err == nil || err.Error() != tc.original.Error() {
				t.Fatalf("forwarded diagnostic = %v, want %v", err, tc.original)
			}
			for _, sentinel := range sentinels {
				if errors.Is(err, sentinel) != (sentinel == tc.want) {
					t.Fatalf("forwarded error %v: errors.Is(%v) = %v", err, sentinel, !(sentinel == tc.want))
				}
			}
			if code := ErrorCodeOf(err); code != tc.code {
				t.Fatalf("forwarded code = %v, want %v", code, tc.code)
			}
		})
	}
}
