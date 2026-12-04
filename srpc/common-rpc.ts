/// <reference lib="es2024.promise" />
import type { Sink, Source } from 'it-stream-types'
import { pushable, type Pushable } from 'it-pushable'
import { CompleteMessage } from '@aptre/protobuf-es-lite'

import {
  ErrorCode,
  Packet,
  type CallData,
  type CallStart,
} from './rpcproto.pb.js'
import {
  ERR_RPC_ABORT,
  errorCodesOf,
  RemoteRPCError,
  TransportError,
} from './errors.js'

const maxBufferedOutgoingPackets = 1

// CommonRPC is common logic between server and client RPCs.
export class CommonRPC {
  // sink is the data sink for incoming messages.
  public readonly sink: Sink<Source<Packet>>
  // source is the packet source for outgoing Packets.
  public readonly source: AsyncIterable<Packet>
  // rpcDataSource is the source for rpc packets.
  public readonly rpcDataSource: AsyncIterable<Uint8Array>

  // _source is used to write to the source.
  private readonly _source: Pushable<Packet> = pushable<Packet>({
    objectMode: true,
  })

  // _rpcDataSource queues incoming rpc messages and the terminal error.
  // The error is queued as an item because ending a pushable with an error
  // discards the messages it buffered.
  private readonly _rpcDataSource = pushable<Uint8Array | Error>({
    objectMode: true,
  })

  // service is the rpc service
  protected service?: string
  // method is the rpc method
  protected method?: string

  // closed indicates this rpc has been closed already.
  private closed?: true | Error
  // remoteError records a remote error or transport failure.
  private remoteError?: Error
  // remoteCompleted records that the remote sent a completion or an error.
  private remoteCompleted = false
  // invocationController cancels the server invocation when the RPC closes.
  private readonly invocationController = new AbortController()

  // writeDrainAbort wakes writers waiting for outbound stream drain on close.
  private readonly writeDrainAbort = new AbortController()

  constructor() {
    this.sink = this._createSink()
    this.source = this._source
    this.rpcDataSource = this.readRpcData()
  }

  // isClosed returns one of: true (closed w/o error), Error (closed w/ error), or false (not closed).
  public get isClosed(): boolean | Error {
    return this.closed ?? false
  }

  // isRemoteCompleted reports whether the remote sent a completion or an error.
  protected get isRemoteCompleted(): boolean {
    return this.remoteCompleted
  }

  // invocationSignal is canceled when the RPC closes.
  protected get invocationSignal(): AbortSignal {
    return this.invocationController.signal
  }

  // writeCallData writes the call data packet.
  public async writeCallData(
    data?: Uint8Array,
    complete?: boolean,
    error?: string,
  ) {
    await this.writeCallDataPacket(data, complete, error)
  }

  // writeCallDataPacket writes a call-data packet with optional drain control.
  private async writeCallDataPacket(
    data?: Uint8Array,
    complete?: boolean,
    error?: string,
    writeOptions?: WritePacketOptions,
    errorCodes: readonly ErrorCode[] = [],
  ) {
    // Encode the diagnostic and transport classification in the same packet.
    const callData: CompleteMessage<CallData> = {
      data: data || new Uint8Array(0),
      dataIsZero: !!data && data.length === 0,
      complete: complete || false,
      error: error || '',
      errorCode: errorCodes[0] ?? ErrorCode.UNKNOWN,
      errorCauses: errorCodes.slice(1),
    }
    await this.writePacket(
      {
        body: {
          case: 'callData',
          value: callData,
        },
      },
      writeOptions,
    )
  }

  // writeCallCancel writes the call cancel packet.
  public async writeCallCancel(waitForDrain = false) {
    await this.writePacket(
      {
        body: {
          case: 'callCancel',
          value: true,
        },
      },
      { waitForDrain: false },
    )
    if (waitForDrain) {
      await this._source.onEmpty({ signal: this.writeDrainAbort.signal })
    }
  }

  // writeCallDataFromSource writes all call data from the iterable.
  public async writeCallDataFromSource(dataSource: AsyncIterable<Uint8Array>) {
    try {
      for await (const data of dataSource) {
        await this.writeCallData(data)
      }
      await this.writeCallData(undefined, true)
    } catch (err) {
      this.close(err as Error)
    }
  }

  // writePacket writes a packet to the stream.
  protected async writePacket(packet: Packet, options?: WritePacketOptions) {
    if (this.closed && !options?.allowClosed) {
      throw new Error(ERR_RPC_ABORT)
    }
    this._source.push(packet)
    if (
      options?.waitForDrain === false ||
      this._source.readableLength <= maxBufferedOutgoingPackets
    ) {
      return
    }
    try {
      await this._source.onEmpty({ signal: this.writeDrainAbort.signal })
    } catch (err) {
      if (this.closed) {
        throw new Error(ERR_RPC_ABORT, { cause: err })
      }
      throw err
    }
  }

  // handleMessage handles an incoming encoded Packet.
  //
  // note: closes the stream if any error is thrown.
  public async handleMessage(message: Uint8Array) {
    return this.handlePacket(Packet.fromBinary(message))
  }

  // handlePacket handles an incoming packet.
  //
  // note: closes the stream if any error is thrown.
  public async handlePacket(packet: Packet) {
    // console.log('handlePacket', packet)
    try {
      switch (packet?.body?.case) {
        case 'callStart':
          await this.handleCallStart(packet.body.value)
          break
        case 'callData':
          await this.handleCallData(packet.body.value)
          break
        case 'callCancel':
          if (packet.body.value) {
            await this.handleCallCancel()
          }
          break
      }
    } catch (err) {
      let asError = err as Error
      if (!asError?.message) {
        asError = new Error('error handling packet')
      }
      this.close(asError)
      // throw asError
    }
  }

  // handleCallStart handles a CallStart packet.
  public async handleCallStart(packet: Partial<CallStart>) {
    // no-op
    throw new Error(
      `unexpected call start: ${packet.rpcService}/${packet.rpcMethod}`,
    )
  }

  // pushRpcData pushes incoming rpc data to the rpc data source.
  protected pushRpcData(
    data: Uint8Array | undefined,
    dataIsZero: boolean | undefined,
  ) {
    if (dataIsZero) {
      if (!data || data.length !== 0) {
        data = new Uint8Array(0)
      }
    } else if (!data || data.length === 0) {
      return
    }
    this._rpcDataSource.push(data)
  }

  // handleCallData handles a CallData packet.
  public async handleCallData(packet: Partial<CallData>) {
    if (!this.service || !this.method) {
      throw new Error('call start must be sent before call data')
    }

    this.pushRpcData(packet.data, packet.dataIsZero)
    // Decode transport identity independently of the remote diagnostic.
    const code = packet.errorCode ?? ErrorCode.UNKNOWN
    const remoteError =
      code === ErrorCode.RESET || code === ErrorCode.CLOSED_BEFORE_COMPLETION
        ? new TransportError(code, packet.error ?? '', packet.errorCauses ?? [])
        : packet.error || code !== ErrorCode.UNKNOWN
          ? new RemoteRPCError(
              this.service,
              this.method,
              packet.error ?? '',
              code,
              code === ErrorCode.UNKNOWN ? [] : (packet.errorCauses ?? []),
            )
          : undefined
    if (remoteError) {
      this.remoteError ??= remoteError
      this.invocationController.abort()
    }
    if (packet.complete || remoteError) {
      this.remoteCompleted = true
      this.endRpcData(remoteError)
    }
  }

  // handleCallCancel aborts the invocation and closes the call.
  public async handleCallCancel() {
    await this.close(new Error(ERR_RPC_ABORT))
  }

  // close closes the call, optionally with an error.
  public async close(err?: Error) {
    if (this.closed) {
      return
    }
    this.closed = err ?? true
    if (!this.remoteError && err) {
      this.remoteError = err
    }
    this.invocationController.abort()
    // note: this does nothing if _source is already ended.
    // A code with empty text still fails the call: without it, complete
    // alone would read as success.
    const codes = err ? errorCodesOf(err) : []
    if (err && (err.message || codes.length !== 0)) {
      await this.writeCallDataPacket(
        undefined,
        true,
        err.message,
        {
          allowClosed: true,
          waitForDrain: false,
        },
        codes,
      )
    }
    this.writeDrainAbort.abort()
    this._source.end()
    this.endRpcData(err)
  }

  // endRpcData ends the rpc message source after its buffered messages,
  // optionally with an error.
  private endRpcData(err?: Error) {
    if (err) {
      this._rpcDataSource.push(err)
    }
    this._rpcDataSource.end()
  }

  // readRpcData yields the buffered rpc messages, then throws the terminal
  // error, if any.
  private async *readRpcData(): AsyncGenerator<Uint8Array> {
    for await (const item of this._rpcDataSource) {
      if (item instanceof Error) {
        throw item
      }
      yield item
    }
  }

  // handleSourceEnd handles the end of the incoming packet source.
  protected async handleSourceEnd() {
    // no-op
  }

  private _createSink(): Sink<Source<Packet>> {
    return async (source: Source<Packet>) => {
      try {
        if (Symbol.asyncIterator in source) {
          for await (const msg of source) {
            await this.handlePacket(msg)
          }
        } else {
          for (const msg of source) {
            await this.handlePacket(msg)
          }
        }
        await this.handleSourceEnd()
      } catch (err) {
        this.close(err as Error)
      }
    }
  }
}

interface WritePacketOptions {
  allowClosed?: boolean
  waitForDrain?: boolean
}
