import { pushable, Pushable } from 'it-pushable'
import { Source, Sink } from 'it-stream-types'
import { Message } from '@aptre/protobuf-es-lite'

import { RpcStreamPacket } from './rpcstream.pb.js'
import {
  OpenStreamFunc,
  PacketStream,
  HandleStreamFunc,
} from '../srpc/stream.js'
import { MessageStream } from '../srpc/message.js'
import {
  closeIterator,
  sourceIterator,
  TerminationGate,
} from '../srpc/termination.js'

// RpcStreamCaller is the RPC client function to start a RpcStream.
export type RpcStreamCaller = (
  request: MessageStream<RpcStreamPacket>,
  abortSignal?: AbortSignal,
) => MessageStream<RpcStreamPacket>

// openRpcStream attempts to open a stream over a RPC call.
// if waitAck is set, waits for the remote to ack the stream before returning.
export async function openRpcStream(
  componentId: string,
  caller: RpcStreamCaller,
  waitAck?: boolean,
): Promise<PacketStream> {
  const abortController = new AbortController()
  const packetTx = pushable<RpcStreamPacket>({
    objectMode: true,
  })
  const packetRx = caller(packetTx, abortController.signal)

  // write the component id
  packetTx.push({
    body: {
      case: 'init',
      value: { componentId },
    },
  })

  // construct packet stream
  const packetIt = packetRx[Symbol.asyncIterator]()

  // wait for ack, if set.
  if (waitAck) {
    try {
      const ackPacketIt = await packetIt.next()
      if (ackPacketIt.done) {
        throw new Error(`rpcstream: closed before ack packet`)
      }
      const ackPacket = ackPacketIt.value
      const ackBody = ackPacket?.body
      if (!ackBody || ackBody.case !== 'ack') {
        const msgType = ackBody?.case || 'none'
        throw new Error(`rpcstream: expected ack packet but got ${msgType}`)
      }
      const errStr = ackBody.value?.error
      if (errStr) {
        throw new Error(`rpcstream: remote: ${errStr}`)
      }
    } catch (err) {
      packetTx.end()
      abortController.abort()
      closeIterator(packetIt)
      throw err
    }
  }

  // build & return the data stream
  return new RpcStream(packetTx, packetIt, (err?: Error) => {
    closeIterator(packetIt)
    if (err) {
      abortController.abort()
    }
  })
}

// buildRpcStreamOpenStream builds a OpenStream func with a RpcStream.
export function buildRpcStreamOpenStream(
  componentId: string,
  caller: RpcStreamCaller,
): OpenStreamFunc {
  return async (): Promise<PacketStream> => {
    return openRpcStream(componentId, caller)
  }
}

// RpcStreamHandler handles an incoming RPC stream.
// implemented by server.handleDuplex.
// return the result of pipe()
export type RpcStreamHandler = HandleStreamFunc

// RpcStreamGetter looks up the handler to use for the given Component ID.
// If null is returned, throws an error: "not implemented"
export type RpcStreamGetter = (
  componentId: string,
) => Promise<RpcStreamHandler | null>

// handleRpcStream handles an incoming RPC stream (remote is the initiator).
export async function* handleRpcStream(
  packetRx: AsyncIterator<Message<RpcStreamPacket>>,
  getter: RpcStreamGetter,
): AsyncIterable<Message<RpcStreamPacket>> {
  // read the component id
  const initRpcStreamIt = await packetRx.next()
  if (initRpcStreamIt.done) {
    throw new Error('closed before init received')
  }

  const initRpcStreamPacket = initRpcStreamIt.value

  // ensure we received an init packet
  if (initRpcStreamPacket?.body?.case !== 'init') {
    throw new Error('expected init packet')
  }

  // lookup the server for the component id.
  let handler: RpcStreamHandler | null = null
  let err: Error | undefined
  try {
    handler = await getter(initRpcStreamPacket.body.value.componentId ?? '')
  } catch (errAny) {
    err = errAny as Error
    if (!err) {
      err = new Error(`rpc getter failed`)
    } else if (!err.message) {
      err = new Error(`rpc getter failed: ${err}`)
    }
  }

  if (!handler && !err) {
    err = new Error('not implemented')
  }

  yield* [
    {
      body: {
        case: 'ack' as const,
        value: {
          error: err?.message || '',
        },
      },
    },
  ]

  if (err) {
    throw err
  }

  // build the outgoing packet sink & the packet source
  const packetTx: Pushable<RpcStreamPacket> = pushable({ objectMode: true })

  // start the handler
  const rpcStream = new RpcStream(packetTx, packetRx, () =>
    closeIterator(packetRx),
  )
  handler!(rpcStream)
    .catch((err) => packetTx.end(err))
    .then(() => packetTx.end())

  // process packets
  try {
    for await (const packet of packetTx) {
      yield* [packet]
    }
  } finally {
    await rpcStream.close()
  }
}

// RpcStream implements the PacketStream on top of a RPC call.
// Note: expects the stream to already have been negotiated.
export class RpcStream implements PacketStream {
  // source is the source for incoming Uint8Array packets.
  public readonly source: AsyncGenerator<Uint8Array>
  // sink is the sink for outgoing Uint8Array packets.
  public readonly sink: Sink<Source<Uint8Array>, Promise<void>>

  // _packetRx receives packets from the remote.
  private readonly _packetRx: AsyncIterator<Message<RpcStreamPacket>>
  // _packetTx writes packets to the remote.
  private readonly _packetTx: {
    push: (val: Message<RpcStreamPacket>) => void
    end: (err?: Error) => void
  }

  private readonly _termination = new TerminationGate()
  private readonly _cancelRpc: (err?: Error) => void

  // packetTx writes packets to the remote.
  // packetRx receives packets from the remote.
  constructor(
    packetTx: Pushable<Message<RpcStreamPacket>>,
    packetRx: AsyncIterator<Message<RpcStreamPacket>>,
    cancelRpc: (err?: Error) => void = () => closeIterator(packetRx),
  ) {
    this._packetTx = packetTx
    this._packetRx = packetRx
    this._cancelRpc = cancelRpc
    this.sink = this._createSink()
    this.source = this._createSource()
  }

  // close cleanly ends both directions of the stream.
  public async close(): Promise<void> {
    if (this._termination.terminate()) {
      this._packetTx.end()
      this._cancelRpc()
    }
  }

  // abort ends both directions of the stream with err.
  public abort(err: Error): void {
    if (this._termination.terminate(err)) {
      this._packetTx.end(err)
      this._cancelRpc(err)
    }
  }

  // _createSink initializes the sink field.
  private _createSink(): Sink<Source<Uint8Array>, Promise<void>> {
    return async (source: Source<Uint8Array>) => {
      const iterator = sourceIterator(source)
      try {
        while (true) {
          const next = await this._termination.next(iterator)
          if ('terminated' in next) {
            if (next.error) throw next.error
            return
          }
          if ('error' in next) throw next.error
          if (next.result.done) {
            this._packetTx.end()
            return
          }
          if (this._termination.terminated) return
          this._packetTx.push({
            body: { case: 'data', value: next.result.value },
          })
        }
      } catch (err) {
        const error = err instanceof Error ? err : new Error(String(err))
        this.abort(error)
        throw error
      } finally {
        closeIterator(iterator)
      }
    }
  }

  // _createSource initializes the source field.
  private _createSource(): AsyncGenerator<Uint8Array> {
    const packetRx = this._packetRx
    const termination = this._termination
    return (async function* () {
      try {
        while (true) {
          const next = await termination.next(packetRx)
          if ('terminated' in next) {
            if (next.error) throw next.error
            return
          }
          if ('error' in next) throw next.error
          if (next.result.done) return
          const body = next.result.value?.body
          if (!body) continue
          switch (body.case) {
            case 'ack':
              if (body.value.error?.length) throw new Error(body.value.error)
              break
            case 'data':
              yield body.value
              break
          }
        }
      } finally {
        closeIterator(packetRx)
      }
    })()
  }
}
