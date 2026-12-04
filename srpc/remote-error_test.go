package srpc

import (
	"context"
	stderrors "errors"
	"fmt"
	"slices"
	"testing"

	"github.com/pkg/errors"
)

// errTestApplication is an application sentinel registered for the tests.
var errTestApplication = errors.New("test application refusal")

// errTestOutcome is a second application sentinel, one that must survive
// whatever order a chain names it in, as an unknown commit outcome must.
var errTestOutcome = errors.New("test outcome unknown")

// testApplicationCode and testOutcomeCode are the codes registered for the
// test sentinels.
const (
	testApplicationCode = MinApplicationErrorCode + 7
	testOutcomeCode     = MinApplicationErrorCode + 8
)

func init() {
	RegisterErrorCode(testApplicationCode, errTestApplication)
	RegisterErrorCode(testOutcomeCode, errTestOutcome)
}

// classifiedError is an outer identity wrapping an inner one, as an unknown
// outcome wraps the deadline that interrupted it.
type classifiedError struct {
	outer, inner error
}

func (e *classifiedError) Error() string        { return e.outer.Error() + ": " + e.inner.Error() }
func (e *classifiedError) Is(target error) bool { return target == e.outer }
func (e *classifiedError) Unwrap() error        { return e.inner }

// TestForwardedRemoteError preserves an error's identities across two proxy
// hops: transport loss, registered application sentinels, wrapped errors,
// nested and joined identities in either order, and codes no sentinel claims.
// For every registered sentinel, errors.Is on the forwarded error answers as
// it does on the original. A message that only matches a sentinel's text
// gains no identity.
func TestForwardedRemoteError(t *testing.T) {
	sentinels := []error{ErrReset, ErrClosedBeforeCompletion, context.DeadlineExceeded, errTestApplication, errTestOutcome}
	for _, tc := range []struct {
		original error
		// codes are the identities the forwarded error carries, outermost first.
		codes []ErrorCode
	}{
		{ErrReset, []ErrorCode{ErrorCode_ERROR_CODE_RESET}},
		{errors.Wrap(ErrReset, "plugin transport"), []ErrorCode{ErrorCode_ERROR_CODE_RESET}},
		{ErrClosedBeforeCompletion, []ErrorCode{ErrorCode_ERROR_CODE_CLOSED_BEFORE_COMPLETION}},
		{errors.Wrap(ErrClosedBeforeCompletion, "plugin transport"), []ErrorCode{ErrorCode_ERROR_CODE_CLOSED_BEFORE_COMPLETION}},
		{errors.New(ErrReset.Error()), nil},
		{errors.Wrap(context.DeadlineExceeded, "commit"), []ErrorCode{ErrorCode_ERROR_CODE_DEADLINE_EXCEEDED}},
		{errors.Wrap(errTestApplication, "replay"), []ErrorCode{testApplicationCode}},
		{&classifiedError{outer: errTestApplication, inner: context.DeadlineExceeded}, []ErrorCode{testApplicationCode, ErrorCode_ERROR_CODE_DEADLINE_EXCEEDED}},
		{stderrors.Join(fmt.Errorf("head moved: %w", errTestApplication), errTestOutcome), []ErrorCode{testApplicationCode, testOutcomeCode}},
		{stderrors.Join(errTestOutcome, errTestApplication), []ErrorCode{testOutcomeCode, testApplicationCode}},
		{fmt.Errorf("%w: %w", errTestApplication, errors.Wrap(errTestOutcome, "settle")), []ErrorCode{testApplicationCode, testOutcomeCode}},
		{NewRemoteError("unregistered", MinApplicationErrorCode+99, testOutcomeCode), []ErrorCode{MinApplicationErrorCode + 99, testOutcomeCode}},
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
				if got, want := errors.Is(err, sentinel), errors.Is(tc.original, sentinel); got != want {
					t.Fatalf("forwarded error %v: errors.Is(%v) = %v, want %v", err, sentinel, got, want)
				}
			}
			if codes := ErrorCodesOf(err); !slices.Equal(codes, tc.codes) {
				t.Fatalf("forwarded codes = %v, want %v", codes, tc.codes)
			}
			if local := RemoteErrorOf(tc.original); local.Error() != err.Error() || !slices.Equal(local.Codes(), tc.codes) {
				t.Fatalf("RemoteErrorOf = %v %v, want the forwarded error", local, local.Codes())
			}
		})
	}
}
