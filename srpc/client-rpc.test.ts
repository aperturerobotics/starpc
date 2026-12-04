import { describe, expect, it } from 'vitest'

import { ClientRPC } from './client-rpc.js'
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
