import { ErrorCode } from './rpcproto.pb.js'

// ERR_RPC_ABORT is returned if the RPC was aborted.
export const ERR_RPC_ABORT = 'ERR_RPC_ABORT'

// isAbortError checks if the error object is ERR_RPC_ABORT.
export function isAbortError(err: unknown): boolean {
  if (typeof err !== 'object') {
    return false
  }
  const message = (err as Error).message
  return message === ERR_RPC_ABORT
}

// ERR_CLOSED_BEFORE_COMPLETION is returned if the stream closed before the
// remote sent a completion or an error. The call has no verdict: the handler
// may have finished with its answer lost in the transport, or it may never
// have run.
export const ERR_CLOSED_BEFORE_COMPLETION = 'ERR_CLOSED_BEFORE_COMPLETION'

// isClosedBeforeCompletionError checks if the error object is
// ERR_CLOSED_BEFORE_COMPLETION.
export function isClosedBeforeCompletionError(err: unknown): boolean {
  if (typeof err !== 'object') {
    return false
  }
  if (err instanceof TransportError) {
    return err.code === ErrorCode.CLOSED_BEFORE_COMPLETION
  }
  const message = (err as Error).message
  return message === ERR_CLOSED_BEFORE_COMPLETION
}

/** TransportError preserves a transport failure received through RPC forwarding. */
export class TransportError extends Error {
  /** code is the schema-defined transport classification. */
  public readonly code: ErrorCode
  /** causes are the further identities of the remote error chain, in order. */
  public readonly causes: readonly ErrorCode[]

  constructor(
    code: ErrorCode,
    message: string,
    causes: readonly ErrorCode[] = [],
  ) {
    super(message)
    this.name = 'TransportError'
    this.code = code
    this.causes = causes
  }
}

// ERR_STREAM_IDLE is returned if the stream idle timeout was exceeded.
export const ERR_STREAM_IDLE = 'ERR_STREAM_IDLE'

// isStreamIdleError checks if the error object is ERR_STREAM_IDLE.
export function isStreamIdleError(err: unknown): boolean {
  if (typeof err !== 'object') {
    return false
  }
  const message = (err as Error).message
  return message === ERR_STREAM_IDLE
}

// RemoteRPCError is returned when the remote peer completes an RPC with an
// error response.
export class RemoteRPCError extends Error {
  public readonly rpcService: string
  public readonly rpcMethod: string
  public readonly rpcError: string
  /**
   * code identifies the error across the RPC boundary: the outermost identity
   * of the remote error chain. Codes at or above 1024 belong to the
   * application that registered them; close() forwards the code unchanged.
   */
  public readonly code: ErrorCode
  /** causes are the further identities of the remote error chain, in order. */
  public readonly causes: readonly ErrorCode[]

  constructor(
    rpcService: string,
    rpcMethod: string,
    rpcError: string,
    code: ErrorCode = ErrorCode.UNKNOWN,
    causes: readonly ErrorCode[] = [],
  ) {
    super(rpcError)
    this.name = 'RemoteRPCError'
    this.rpcService = rpcService
    this.rpcMethod = rpcMethod
    this.rpcError = rpcError
    this.code = code
    this.causes = causes
  }
}

// errorCodesOf returns the identities that describe err on the wire, outermost
// first, or an empty list for none: the code and causes of the outermost
// TransportError or RemoteRPCError on its cause chain, or
// CLOSED_BEFORE_COMPLETION for that error's message. It matches the classes by
// name, so an error from another bundled copy of starpc keeps its codes.
export function errorCodesOf(err: unknown): ErrorCode[] {
  for (let at = err, depth = 0; at && depth < 32; depth++) {
    if (typeof at !== 'object') {
      break
    }
    const e = at as {
      name?: unknown
      code?: unknown
      causes?: unknown
      cause?: unknown
    }
    if (
      (e.name === 'TransportError' || e.name === 'RemoteRPCError') &&
      typeof e.code === 'number'
    ) {
      const causes = Array.isArray(e.causes) ? (e.causes as ErrorCode[]) : []
      return e.code === ErrorCode.UNKNOWN
        ? []
        : [e.code as ErrorCode, ...causes]
    }
    if (isClosedBeforeCompletionError(at)) {
      return [ErrorCode.CLOSED_BEFORE_COMPLETION]
    }
    at = e.cause
  }
  return []
}

// castToError casts an object to an Error.
// if err is a string, uses it as the message.
// if err is undefined, returns new Error(defaultMsg)
export function castToError(err: any, defaultMsg?: string): Error {
  defaultMsg = defaultMsg || 'error'
  if (!err) {
    return new Error(defaultMsg)
  }
  if (typeof err === 'string') {
    return new Error(err)
  }
  const asError = err as Error
  if (asError.message) {
    return asError
  }
  if (err.toString) {
    const errString = err.toString()
    if (errString) {
      return new Error(errString)
    }
  }
  return new Error(defaultMsg)
}
