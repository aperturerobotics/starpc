import { describe, expect, it, vi } from 'vitest'
import { pushable } from 'it-pushable'

import { ChannelStream } from './channel.js'

describe('ChannelStream', () => {
  it('recognizes MessagePort implementations from another realm', () => {
    const port = {
      close: vi.fn(),
      onmessage: null,
      postMessage: vi.fn(),
      start: vi.fn(),
    } as unknown as MessagePort

    const stream = new ChannelStream<Uint8Array>('client', port)
    try {
      expect(port.start).toHaveBeenCalledOnce()
      expect(port.postMessage).toHaveBeenCalledWith({
        ack: true,
        from: 'client',
      })
    } finally {
      stream.close()
    }
  })

  it('keeps MessagePort peer writes open after local source completes normally', async () => {
    const { port1, port2 } = new MessageChannel()
    const client = new ChannelStream<Uint8Array>('client', port1)
    const server = new ChannelStream<Uint8Array>('server', port2)
    await expectPeerWriteAfterLocalSourceCompletes(client, server)
  })

  it('keeps BroadcastChannel peer writes open after local source completes normally', async () => {
    const channelName = `channel-stream-${Date.now()}-${Math.random()}`
    const clientToServer = `${channelName}-client-to-server`
    const serverToClient = `${channelName}-server-to-client`
    const client = new ChannelStream<Uint8Array>('client', {
      tx: new BroadcastChannel(clientToServer),
      rx: new BroadcastChannel(serverToClient),
    })
    const server = new ChannelStream<Uint8Array>('server', {
      tx: new BroadcastChannel(serverToClient),
      rx: new BroadcastChannel(clientToServer),
    })
    await expectPeerWriteAfterLocalSourceCompletes(client, server)
  })

  it('propagates explicit close errors as full teardown', async () => {
    const { port1, port2 } = new MessageChannel()
    const active = new ChannelStream<Uint8Array>('active', port1)
    const passive = new ChannelStream<Uint8Array>('passive', port2)
    const next = passive.source[Symbol.asyncIterator]().next()

    try {
      active.close(new Error('boom'))

      await expect(next).rejects.toThrow('boom')
      expect((passive as any).closed).toBe(true)
      expect(port2.onmessage).toBe(null)
    } finally {
      active.close()
      passive.close()
    }
  })

  it('tears down a MessagePort stream loudly when a null payload arrives', async () => {
    // Open a MessagePort ChannelStream and listen for peer teardown messages.
    const { port1, port2 } = new MessageChannel()
    const stream = new ChannelStream<Uint8Array>('server', port1, {
      remoteOpen: true,
    })
    const receivedOnPeer: unknown[] = []
    port2.onmessage = (ev) => {
      receivedOnPeer.push(ev.data)
    }
    port2.start()
    const next = stream.source[Symbol.asyncIterator]().next()

    // Deliver a null payload simulating a dropped Electron MessagePortMain frame.
    try {
      port2.postMessage(null)

      await expect(next).rejects.toThrow(
        'channel stream: received non-object message (got null)',
      )
      expect((stream as any).closed).toBe(true)
      expect(port1.onmessage).toBe(null)
      await vi.waitFor(() => {
        expect(receivedOnPeer).toContainEqual(
          expect.objectContaining({
            closed: true,
            from: 'server',
            teardown: true,
          }),
        )
      })
    } finally {
      stream.close()
      port2.close()
    }
  })

  it('tears down a MessagePort stream loudly when a primitive payload arrives', async () => {
    // Open a MessagePort ChannelStream and start reading from its source.
    const { port1, port2 } = new MessageChannel()
    const stream = new ChannelStream<Uint8Array>('server', port1, {
      remoteOpen: true,
    })
    const next = stream.source[Symbol.asyncIterator]().next()

    // Deliver a non-object string payload and require immediate stream failure.
    try {
      port2.postMessage('corrupt')

      await expect(next).rejects.toThrow(
        'channel stream: received non-object message (got string)',
      )
      expect((stream as any).closed).toBe(true)
      expect(port1.onmessage).toBe(null)
    } finally {
      stream.close()
      port2.close()
    }
  })

  it('ignores non-object messages on BroadcastChannel streams', async () => {
    // Open a BroadcastChannel stream pair and an unrelated channel on the same name.
    const channelName = `channel-stream-bc-null-${Date.now()}-${Math.random()}`
    const clientToServer = `${channelName}-c2s`
    const serverToClient = `${channelName}-s2c`
    const client = new ChannelStream<Uint8Array>('client', {
      tx: new BroadcastChannel(clientToServer),
      rx: new BroadcastChannel(serverToClient),
    })
    const server = new ChannelStream<Uint8Array>('server', {
      tx: new BroadcastChannel(serverToClient),
      rx: new BroadcastChannel(clientToServer),
    })
    const noise = new BroadcastChannel(clientToServer)

    // Post a null noise message and confirm normal RPC traffic still succeeds.
    try {
      noise.postMessage(null)
      await expectPeerWriteAfterLocalSourceCompletes(client, server)
    } finally {
      noise.close()
      client.close()
      server.close()
    }
  })
})

async function expectPeerWriteAfterLocalSourceCompletes(
  client: ChannelStream<Uint8Array>,
  server: ChannelStream<Uint8Array>,
) {
  const clientWrites = pushable<Uint8Array>({ objectMode: true })
  const serverWrites = pushable<Uint8Array>({ objectMode: true })
  const clientSink = client.sink(clientWrites)
  const serverSink = server.sink(serverWrites)
  const clientReads = client.source[Symbol.asyncIterator]()
  const serverReads = server.source[Symbol.asyncIterator]()

  try {
    const request = new Uint8Array([1, 2, 3])
    clientWrites.push(request)

    await expect(serverReads.next()).resolves.toEqual({
      done: false,
      value: request,
    })

    clientWrites.end()
    await expect(serverReads.next()).resolves.toEqual({
      done: true,
      value: undefined,
    })

    const response = new Uint8Array([4, 5, 6])
    serverWrites.push(response)
    await expect(clientReads.next()).resolves.toEqual({
      done: false,
      value: response,
    })

    serverWrites.end()
    await expect(clientSink).resolves.toBeUndefined()
    await expect(serverSink).resolves.toBeUndefined()
    await expect(clientReads.next()).resolves.toEqual({
      done: true,
      value: undefined,
    })
    expect((client as any).closed).toBe(true)
    expect((server as any).closed).toBe(true)
  } finally {
    client.close()
    server.close()
  }
}
