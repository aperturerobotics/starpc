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
// diagnostic and the identities its error chain held, outermost first.
// errors.Is matches it against each sentinel this process registered for one
// of its codes. Forwarded, it keeps every code, even through a process that
// registers no sentinel for some of them.
type RemoteError struct {
	// codes are the error's identities from the completion packet, in the
	// order errors.Is walked the remote chain.
	codes []ErrorCode
	// message is the original diagnostic, without forwarding prefixes.
	message string
}

// NewRemoteError constructs the error a remote end reported with codes, the
// identities its chain held, outermost first.
func NewRemoteError(message string, codes ...ErrorCode) *RemoteError {
	return &RemoteError{codes: slices.Clone(codes), message: message}
}

// RemoteErrorOf returns err as a caller receives it across a call: its text
// and the identities ErrorCodesOf finds, or nil for a nil err.
func RemoteErrorOf(err error) *RemoteError {
	if err == nil {
		return nil
	}
	return &RemoteError{codes: ErrorCodesOf(err), message: err.Error()}
}

// Error returns the original remote diagnostic.
func (e *RemoteError) Error() string {
	return e.message
}

// Codes returns the error's identities as the remote end reported them,
// outermost first. The caller must not modify the slice.
func (e *RemoteError) Codes() []ErrorCode {
	return e.codes
}

// Unwrap returns the sentinels this process registered for the error's codes.
func (e *RemoteError) Unwrap() []error {
	byCode := errorCodes.Load().byCode
	var sentinels []error
	for _, code := range e.codes {
		if r := byCode[code]; r != nil {
			sentinels = append(sentinels, r.sentinel)
		}
	}
	return sentinels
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

// ErrorCodesOf returns the identities that describe err on the wire,
// outermost first, or nil for none. It walks err's whole chain in the order
// errors.Is does and collects each identity once: a registered sentinel, in
// ascending code order where one link matches several, and every code of a
// RemoteError, even one this process registers no sentinel for. Sending every
// identity keeps errors.Is on the receiver equal to errors.Is on the sender
// for each registered sentinel, whatever order the chain names them in.
func ErrorCodesOf(err error) []ErrorCode {
	return errorCodes.Load().appendCodes(nil, err)
}

// appendCodes appends the identities on err's chain that codes lacks.
func (reg *codeRegistry) appendCodes(codes []ErrorCode, err error) []ErrorCode {
	for err != nil {
		// A remote error's codes are its whole chain, and its Unwrap only
		// repeats the registered part of them.
		if remote, ok := err.(*RemoteError); ok {
			for _, code := range remote.codes {
				codes = appendCode(codes, code)
			}
			return codes
		}

		// Collect the sentinels this link is, then walk its causes.
		for _, r := range reg.sorted {
			if r.matches(err) {
				codes = appendCode(codes, r.code)
			}
		}
		switch x := err.(type) {
		case interface{ Unwrap() error }:
			err = x.Unwrap()
		case interface{ Unwrap() []error }:
			for _, cause := range x.Unwrap() {
				codes = reg.appendCodes(codes, cause)
			}
			return codes
		default:
			return codes
		}
	}
	return codes
}

// appendCode appends code unless codes already holds it or it is unknown.
func appendCode(codes []ErrorCode, code ErrorCode) []ErrorCode {
	if code == ErrorCode_ERROR_CODE_UNKNOWN || slices.Contains(codes, code) {
		return codes
	}
	return append(codes, code)
}
