package srpc

import (
	"context"
	"maps"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
)

// MinApplicationErrorCode is the first ErrorCode an application may register
// with RegisterErrorCode. Codes below it belong to starpc.
const MinApplicationErrorCode ErrorCode = 1024

// RemoteError is a call's error as the remote end reported it: the remote
// diagnostic and its ErrorCode. errors.Is matches it against the sentinel this
// process registered for its code, if any. Forwarded, it keeps its code even
// through a process that registers no sentinel for it.
type RemoteError struct {
	// code is the error's identity received in the completion packet.
	code ErrorCode
	// message is the original diagnostic, without forwarding prefixes.
	message string
}

// NewRemoteError constructs the error a remote end reported with code.
func NewRemoteError(code ErrorCode, message string) *RemoteError {
	return &RemoteError{code: code, message: message}
}

// Error returns the original remote diagnostic.
func (e *RemoteError) Error() string {
	return e.message
}

// Code returns the error's identity as the remote end reported it.
func (e *RemoteError) Code() ErrorCode {
	return e.code
}

// Unwrap returns the sentinel this process registered for the error's code,
// or nil when none is registered.
func (e *RemoteError) Unwrap() error {
	if r := errorCodes.Load().byCode[e.code]; r != nil {
		return r.sentinel
	}
	return nil
}

// registeredCode is one sentinel and the code that identifies it on the wire.
type registeredCode struct {
	code     ErrorCode
	sentinel error
	// comparable is whether == may compare an error against sentinel.
	comparable bool
}

// matches reports whether err itself, not a cause it wraps, is the sentinel:
// the single-node test errors.Is applies at each step of its walk.
func (r *registeredCode) matches(err error) bool {
	if r.comparable && err == r.sentinel {
		return true
	}
	x, ok := err.(interface{ Is(error) bool })
	return ok && x.Is(r.sentinel)
}

// codeRegistry is an immutable set of registrations. Registration replaces
// it whole, so a lookup reads it without a lock.
type codeRegistry struct {
	// byCode maps each code to its registration.
	byCode map[ErrorCode]*registeredCode
	// sorted holds every registration in ascending code order.
	sorted []*registeredCode
}

// errorCodes is the process's current registry. Registration happens at
// package init; lookups happen once per failed call.
var (
	errorCodes   = newErrorCodes()
	errorCodesMu sync.Mutex
)

// newErrorCodes returns an empty registry. The package-level initializer runs
// it before any init, so an init in any file of this package may register.
func newErrorCodes() *atomic.Pointer[codeRegistry] {
	p := new(atomic.Pointer[codeRegistry])
	p.Store(&codeRegistry{byCode: make(map[ErrorCode]*registeredCode)})
	return p
}

func init() {
	registerErrorCode(ErrorCode_ERROR_CODE_RESET, ErrReset)
	registerErrorCode(ErrorCode_ERROR_CODE_CLOSED_BEFORE_COMPLETION, ErrClosedBeforeCompletion)
	registerErrorCode(ErrorCode_ERROR_CODE_DEADLINE_EXCEEDED, context.DeadlineExceeded)
}

// RegisterErrorCode makes sentinel cross a call with its identity: a call
// whose error is or wraps sentinel sends code, and a received error with code
// matches sentinel through errors.Is. Call it from the init of the package
// that defines sentinel, so every process that can produce or test the error
// registers it. It panics on a code below MinApplicationErrorCode, a nil
// sentinel, or a code already registered.
func RegisterErrorCode(code ErrorCode, sentinel error) {
	if code < MinApplicationErrorCode {
		panic("srpc: application error codes start at MinApplicationErrorCode")
	}
	registerErrorCode(code, sentinel)
}

// registerErrorCode publishes a registry that adds sentinel under code.
func registerErrorCode(code ErrorCode, sentinel error) {
	// Refuse a registration that would make an identity ambiguous.
	if sentinel == nil {
		panic("srpc: nil sentinel error")
	}
	errorCodesMu.Lock()
	defer errorCodesMu.Unlock()
	prev := errorCodes.Load()
	if prev.byCode[code] != nil {
		panic("srpc: error code registered twice")
	}

	// Publish a copy that adds the registration in code order.
	r := &registeredCode{
		code:       code,
		sentinel:   sentinel,
		comparable: reflect.TypeOf(sentinel).Comparable(),
	}
	next := &codeRegistry{byCode: maps.Clone(prev.byCode), sorted: slices.Clone(prev.sorted)}
	next.byCode[code] = r
	at, _ := slices.BinarySearchFunc(next.sorted, code, func(r *registeredCode, code ErrorCode) int {
		return int(r.code) - int(code)
	})
	next.sorted = slices.Insert(next.sorted, at, r)
	errorCodes.Store(next)
}

// ErrorCodeOf returns the code that identifies err on the wire, or
// ERROR_CODE_UNKNOWN for none. It walks err's chain from the outside in, in
// the order errors.Is does, and returns the first identity it meets: a
// registered sentinel, the lowest code if one link matches several, or a
// RemoteError, whose code it keeps even when this
// process registers no sentinel for it. The outermost identity wins because
// the wrapper that added it classified the causes beneath it, as an unknown
// outcome classifies the deadline that interrupted a commit.
func ErrorCodeOf(err error) ErrorCode {
	code, _ := errorCodes.Load().codeOf(err)
	return code
}

// codeOf returns the first identity on err's chain and whether it found one.
func (reg *codeRegistry) codeOf(err error) (ErrorCode, bool) {
	for err != nil {
		if remote, ok := err.(*RemoteError); ok {
			return remote.code, true
		}
		for _, r := range reg.sorted {
			if r.matches(err) {
				return r.code, true
			}
		}
		switch x := err.(type) {
		case interface{ Unwrap() error }:
			err = x.Unwrap()
		case interface{ Unwrap() []error }:
			for _, cause := range x.Unwrap() {
				if code, ok := reg.codeOf(cause); ok {
					return code, true
				}
			}
			return ErrorCode_ERROR_CODE_UNKNOWN, false
		default:
			return ErrorCode_ERROR_CODE_UNKNOWN, false
		}
	}
	return ErrorCode_ERROR_CODE_UNKNOWN, false
}
