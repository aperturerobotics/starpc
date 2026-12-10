import { describe, expect, it, vi } from 'vitest'
import { pushable } from 'it-pushable'

import { Client } from './client.js'
import { ClientRPC } from './client-rpc.js'
import type { PacketStream } from './stream.js'
import {
  errorCodesOf,
  isClosedBeforeCompletionError,
  RemoteRPCError,
  TransportError,
} from './errors.js'
import { ErrorCode, Packet } from './rpcproto.pb.js'

describe('ClientRPC', () => {
  it('fails a call whose transport ends before the remote completes it', async () => {
    const call = new ClientRPC('svc', 'method')
    await call.sink(packetSource(callDataPacket(new Uint8Array([1]))))

    const received = new Array<number>()
    const read = async () => {
      for await (const data of call.rpcDataSource) {
        received.push(data[0])
      }
    }
    const err = await read().then(
      () => undefined,
      (err: unknown) => err,
    )

    expect(received).toEqual([1])
    expect(isClosedBeforeCompletionError(err)).toBe(true)
    expect(isClosedBeforeCompletionError(call.isClosed)).toBe(true)
  })

  it.each([ErrorCode.RESET, ErrorCode.CLOSED_BEFORE_COMPLETION])(
    'preserves forwarded transport code %s and its diagnostic',
    async (code) => {
      const call = new ClientRPC('svc', 'method')
      await call.sink(
        packetSource(
          Packet.create({
            body: {
              case: 'callData',
              value: {
                error: 'original diagnostic',
                errorCode: code,
                complete: true,
              },
            },
          }),
        ),
      )

      const read = async () => {
        for await (const _ of call.rpcDataSource) {
          throw new Error('unexpected payload')
        }
      }
      const err = await read().catch((error: unknown) => error)
      expect(err).toBeInstanceOf(TransportError)
      expect((err as TransportError).code).toBe(code)
      expect((err as TransportError).message).toBe('original diagnostic')
      expect(isClosedBeforeCompletionError(err)).toBe(
        code === ErrorCode.CLOSED_BEFORE_COMPLETION,
      )
    },
  )

  it('preserves application error codes through the wire encoding', async () => {
    const code = 1031 as ErrorCode
    const cause = 1026 as ErrorCode
    const encoded = Packet.toBinary(
      Packet.create({
        body: {
          case: 'callData',
          value: {
            error: 'replay waits',
            errorCode: code,
            errorCauses: [cause],
            complete: true,
          },
        },
      }),
    )
    const call = new ClientRPC('svc', 'method')
    await call.sink(packetSource(Packet.fromBinary(encoded)))

    const read = async () => {
      for await (const _ of call.rpcDataSource) {
        throw new Error('unexpected payload')
      }
    }
    const err = await read().catch((error: unknown) => error)
    expect(err).toBeInstanceOf(RemoteRPCError)
    expect((err as RemoteRPCError).code).toBe(code)
    expect(errorCodesOf(err)).toEqual([code, cause])
    expect((err as RemoteRPCError).message).toBe('replay waits')
  })

  it('preserves application causes behind a transport code', async () => {
    const cause = 1026 as ErrorCode
    const call = new ClientRPC('svc', 'method')
    await call.sink(
      packetSource(
        Packet.create({
          body: {
            case: 'callData',
            value: {
              error: 'reset',
              errorCode: ErrorCode.RESET,
              errorCauses: [cause],
              complete: true,
            },
          },
        }),
      ),
    )

    const read = async () => {
      for await (const _ of call.rpcDataSource) {
        throw new Error('unexpected payload')
      }
    }
    const err = await read().catch((error: unknown) => error)
    expect(err).toBeInstanceOf(TransportError)
    expect(errorCodesOf(err)).toEqual([ErrorCode.RESET, cause])
  })

  it('forwards application codes whose text is empty', async () => {
    const code = 1031 as ErrorCode
    const cause = 1026 as ErrorCode
    const call = new ClientRPC('svc', 'method')
    const written = new Array<Packet>()
    const drain = (async () => {
      for await (const packet of call.source) {
        written.push(packet)
      }
    })()
    await call.close(new RemoteRPCError('svc', 'method', '', code, [cause]))
    await drain

    const last = written.at(-1)?.body
    expect(last?.case).toBe('callData')
    expect(last?.case === 'callData' && last.value.errorCode).toBe(code)
    expect(last?.case === 'callData' && last.value.errorCauses).toEqual([cause])
    expect(last?.case === 'callData' && last.value.complete).toBe(true)
  })

  it('ends a call cleanly when the remote completes it before the transport ends', async () => {
    const call = new ClientRPC('svc', 'method')
    await call.sink(
      packetSource(
        callDataPacket(new Uint8Array([1])),
        callDataPacket(undefined, true),
      ),
    )

    const received = new Array<number>()
    for await (const data of call.rpcDataSource) {
      received.push(data[0])
    }

    expect(received).toEqual([1])
    expect(call.isClosed).toBe(false)
  })
})

describe('Client stream lifecycle', () => {
  // retainedPacketStream mimics a server (such as HandleResourceRpc) that keeps
  // the outer transport open after sending CallData{complete:true} until the
  // client closes its write side or aborts.
  function retainedPacketStream(responses: Packet[]): {
    stream: PacketStream
    closed: Promise<void>
    aborted: ReturnType<typeof vi.fn>
  } {
    const incoming = pushable<Uint8Array>({ objectMode: true })
    let resolveClosed!: () => void
    const closed = new Promise<void>((resolve) => {
      resolveClosed = resolve
    })
    const aborted = vi.fn(() => {
      incoming.end()
      resolveClosed()
    })
    let responded = false
    const stream: PacketStream = {
      source: incoming,
      sink: async (source) => {
        for await (const _ of source) {
          if (!responded) {
            responded = true
            for (const pkt of responses) {
              incoming.push(Packet.toBinary(pkt))
            }
          }
        }
        incoming.end()
        resolveClosed()
      },
      close: async () => {
        incoming.end()
        resolveClosed()
      },
      abort: aborted,
    }
    return { stream, closed, aborted }
  }

  it('closes the stream after serverStreamingRequest completes on a retained transport', async () => {
    const { stream, closed } = retainedPacketStream([
      callDataPacket(new Uint8Array([7])),
      callDataPacket(undefined, true),
    ])
    const client = new Client(async () => stream)

    const received: number[] = []
    for await (const msg of client.serverStreamingRequest(
      'svc',
      'stream',
      new Uint8Array([1]),
    )) {
      received.push(msg[0])
    }

    expect(received).toEqual([7])
    await closed
  })

  it('closes the stream after request fails with a remote error on a retained transport', async () => {
    const { stream, closed } = retainedPacketStream([
      Packet.create({
        body: {
          case: 'callData',
          value: { error: 'boom', complete: true },
        },
      }),
    ])
    const client = new Client(async () => stream)

    await expect(
      client.request('svc', 'unary', new Uint8Array([1])),
    ).rejects.toThrow('boom')
    await closed
  })

  it('aborts the stream when a serverStreamingRequest consumer breaks early', async () => {
    const { stream, closed, aborted } = retainedPacketStream([
      callDataPacket(new Uint8Array([1])),
      callDataPacket(new Uint8Array([2])),
    ])
    const client = new Client(async () => stream)

    for await (const msg of client.serverStreamingRequest(
      'svc',
      'stream',
      new Uint8Array([1]),
    )) {
      expect(msg[0]).toBe(1)
      break
    }

    await closed
    expect(aborted).toHaveBeenCalled()
  })

  it('aborts the stream when a bidirectionalStreamingRequest consumer breaks early', async () => {
    const { stream, closed, aborted } = retainedPacketStream([
      callDataPacket(new Uint8Array([5])),
    ])
    const client = new Client(async () => stream)
    const tx = pushable<Uint8Array>({ objectMode: true })
    tx.push(new Uint8Array([1]))

    for await (const msg of client.bidirectionalStreamingRequest(
      'svc',
      'bidi',
      tx,
    )) {
      expect(msg[0]).toBe(5)
      break
    }

    await closed
    expect(aborted).toHaveBeenCalled()
  })

  it('aborts a stream if abortSignal fires while openStream is pending', async () => {
    const { stream, aborted } = retainedPacketStream([])
    let resolveOpen!: (s: PacketStream) => void
    let markStarted!: () => void
    const openStarted = new Promise<void>((resolve) => {
      markStarted = resolve
    })
    const client = new Client(
      () =>
        new Promise<PacketStream>((resolve) => {
          resolveOpen = resolve
          markStarted()
        }),
    )
    const controller = new AbortController()
    const pending = client.request(
      'svc',
      'unary',
      new Uint8Array([1]),
      controller.signal,
    )
    await openStarted
    controller.abort()
    resolveOpen(stream)

    await expect(pending).rejects.toThrow('ERR_RPC_ABORT')
    expect(aborted).toHaveBeenCalledOnce()
  })
})

// callDataPacket builds an incoming call-data packet.
function callDataPacket(data?: Uint8Array, complete = false): Packet {
  return Packet.create({
    body: {
      case: 'callData',
      value: {
        data: data ?? new Uint8Array(0),
        dataIsZero: false,
        complete,
        error: '',
      },
    },
  })
}

// packetSource yields packets and then ends like a closed transport.
async function* packetSource(...packets: Packet[]): AsyncGenerator<Packet> {
  for (const packet of packets) {
    yield packet
  }
}
