import { pipe } from 'it-pipe'
import { pushable, Pushable } from 'it-pushable'

import { ERR_RPC_ABORT } from './errors.js'
import type { ProtoRpc } from './proto-rpc.js'
import type { OpenStreamFunc } from './stream.js'
import { ClientRPC } from './client-rpc.js'
import { decodePacketSource, encodePacketSource } from './packet.js'
import { OpenStreamCtr } from './open-stream-ctr.js'

// linkAbortSignal creates a child AbortController canceled when parent aborts.
function linkAbortSignal(parent?: AbortSignal): {
  controller: AbortController
  cleanup: () => void
} {
  const controller = new AbortController()
  if (!parent) {
    return { controller, cleanup: () => undefined }
  }
  if (parent.aborted) {
    controller.abort(parent.reason)
    return { controller, cleanup: () => undefined }
  }
  const onParentAbort = () => controller.abort(parent.reason)
  parent.addEventListener('abort', onParentAbort, { once: true })
  return {
    controller,
    cleanup: () => parent.removeEventListener('abort', onParentAbort),
  }
}

// Client implements the ts-proto Rpc interface with the drpcproto protocol.
export class Client implements ProtoRpc {
  // openStreamCtr contains the OpenStreamFunc.
  private openStreamCtr: OpenStreamCtr

  constructor(openStreamFn?: OpenStreamFunc) {
    this.openStreamCtr = new OpenStreamCtr(openStreamFn || undefined)
  }

  // setOpenStreamFn updates the openStreamFn for the Client.
  public setOpenStreamFn(openStreamFn?: OpenStreamFunc) {
    this.openStreamCtr.set(openStreamFn || undefined)
  }

  // request starts a non-streaming request.
  public async request(
    service: string,
    method: string,
    data: Uint8Array,
    abortSignal?: AbortSignal,
  ): Promise<Uint8Array> {
    const call = await this.startRpc(service, method, data, abortSignal)
    try {
      for await (const response of call.rpcDataSource) {
        await call.close()
        return response
      }
      const err = new Error('empty response')
      await call.close(err)
      throw err
    } catch (err) {
      await call.close()
      throw err
    }
  }

  // clientStreamingRequest starts a client side streaming request.
  public async clientStreamingRequest(
    service: string,
    method: string,
    data: AsyncIterable<Uint8Array>,
    abortSignal?: AbortSignal,
  ): Promise<Uint8Array> {
    const call = await this.startRpc(service, method, null, abortSignal)
    call.writeCallDataFromSource(data).catch((err) => call.close(err))
    try {
      for await (const response of call.rpcDataSource) {
        await call.close()
        return response
      }
      const err = new Error('empty response')
      await call.close(err)
      throw err
    } catch (err) {
      await call.close()
      throw err
    }
  }

  // serverStreamingRequest starts a server-side streaming request.
  public serverStreamingRequest(
    service: string,
    method: string,
    data: Uint8Array,
    abortSignal?: AbortSignal,
  ): AsyncIterable<Uint8Array> {
    const { controller, cleanup } = linkAbortSignal(abortSignal)
    let finished = false
    const serverData: Pushable<Uint8Array> = pushable({
      objectMode: true,
      onEnd: () => {
        if (!finished) {
          controller.abort()
        }
        cleanup()
      },
    })
    void this.startRpc(service, method, data, controller.signal)
      .then(async (call) => {
        try {
          for await (const message of call.rpcDataSource) {
            serverData.push(message)
          }
          finished = true
          serverData.end()
          await call.close()
        } catch (err) {
          finished = true
          serverData.end(err as Error)
          await call.close()
        }
      })
      .catch((err) => {
        finished = true
        serverData.end(err)
      })
      .finally(cleanup)
    return serverData
  }

  // bidirectionalStreamingRequest starts a two-way streaming request.
  public bidirectionalStreamingRequest(
    service: string,
    method: string,
    data: AsyncIterable<Uint8Array>,
    abortSignal?: AbortSignal,
  ): AsyncIterable<Uint8Array> {
    const { controller, cleanup } = linkAbortSignal(abortSignal)
    let finished = false
    const serverData: Pushable<Uint8Array> = pushable({
      objectMode: true,
      onEnd: () => {
        if (!finished) {
          controller.abort()
        }
        cleanup()
      },
    })
    void this.startRpc(service, method, null, controller.signal)
      .then(async (call) => {
        const handleWriteErr = (err: Error) => {
          finished = true
          serverData.end(err)
          void call.close(err)
        }
        call.writeCallDataFromSource(data).catch(handleWriteErr)
        try {
          for await (const message of call.rpcDataSource) {
            serverData.push(message)
          }
          finished = true
          serverData.end()
          await call.close()
        } catch (err) {
          finished = true
          serverData.end(err as Error)
          await call.close()
        }
      })
      .catch((err) => {
        finished = true
        serverData.end(err)
      })
      .finally(cleanup)
    return serverData
  }

  // startRpc is a common utility function to begin a rpc call.
  // throws any error starting the rpc call
  // if data == null and data.length == 0, sends a separate data packet.
  private async startRpc(
    rpcService: string,
    rpcMethod: string,
    data: Uint8Array | null,
    abortSignal?: AbortSignal,
  ): Promise<ClientRPC> {
    if (abortSignal?.aborted) {
      throw new Error(ERR_RPC_ABORT)
    }
    const openStreamFn = await this.openStreamCtr.wait()
    if (abortSignal?.aborted) {
      throw new Error(ERR_RPC_ABORT)
    }
    const stream = await openStreamFn()
    if (abortSignal?.aborted) {
      stream.abort(new Error(ERR_RPC_ABORT))
      throw new Error(ERR_RPC_ABORT)
    }
    const call = new ClientRPC(rpcService, rpcMethod)
    const onAbort = () => {
      if (call.isClosed) return
      const error = new Error(ERR_RPC_ABORT)
      void call.writeCallCancel().catch(() => undefined)
      stream.abort(error)
      void call.close(error).catch(() => undefined)
    }
    abortSignal?.addEventListener('abort', onAbort, { once: true })
    void pipe(stream, decodePacketSource, call, encodePacketSource, stream)
      .then(
        async () => {
          if (call.isClosed instanceof Error) {
            stream.abort(call.isClosed)
            return
          }
          await stream.close()
          await call.close()
        },
        async (err: unknown) => {
          const error = err instanceof Error ? err : new Error(String(err))
          stream.abort(error)
          await call.close(error)
        },
      )
      .finally(() => {
        abortSignal?.removeEventListener('abort', onAbort)
      })
    try {
      await call.writeCallStart(data ?? undefined)
    } catch (err) {
      const error = err instanceof Error ? err : new Error(String(err))
      stream.abort(error)
      await call.close(error)
      throw err
    }
    return call
  }
}
