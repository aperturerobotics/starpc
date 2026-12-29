import http from 'node:http'

import { createServer } from '@aptre/it-ws/server'
import { pipe } from 'it-pipe'
import { WebSocket } from 'ws'

import {
  EchoerClient,
  EchoerDefinition,
  EchoerServer,
  type EchoMsg,
} from '../../echo/index.js'
import {
  Server,
  StreamConn,
  WebSocketConn,
  combineUint8ArrayListTransform,
  createHandler,
  createMux,
  messagePushable,
} from '../../srpc/index.js'

/** startEchoServer serves Echoer over a local WebSocket on an ephemeral port. */
async function startEchoServer(): Promise<{
  url: string
  close: () => Promise<void>
}> {
  // Register Echoer on a new mux and server.
  const mux = createMux()
  const server = new Server(mux.lookupMethod)
  mux.register(createHandler(EchoerDefinition, new EchoerServer(server)))

  // Bind an HTTP server on loopback so only local clients can connect.
  const httpServer = http.createServer()
  const conns = new Set<StreamConn>()
  const wss = createServer({
    server: httpServer,
    onConnection: (stream) => {
      const conn = new StreamConn(server, { direction: 'inbound' })
      conns.add(conn)
      void pipe(stream, conn, combineUint8ArrayListTransform(), stream)
        .catch((err: Error) => conn.close(err))
        .finally(() => {
          conn.close()
          conns.delete(conn)
        })
    },
  })

  // Start listening and resolve the assigned port.
  const port = await new Promise<number>((resolve, reject) => {
    httpServer.once('error', reject)
    httpServer.listen(0, '127.0.0.1', () => {
      const address = httpServer.address()
      if (typeof address === 'string' || address === null) {
        reject(new Error('expected a TCP listening address'))
        return
      }
      resolve(address.port)
    })
  })

  return {
    url: `ws://127.0.0.1:${port}`,
    close: async () => {
      for (const conn of conns) conn.close()
      await wss.close()
    },
  }
}

/** runDemo calls Echo and EchoBidiStream over one WebSocket connection. */
async function runDemo(url: string): Promise<void> {
  // card:start
  // Multiplex Protobuf RPCs over one WebSocket.
  const ws = new WebSocket(url)
  const conn = new WebSocketConn(ws, 'outbound')
  const rpc = new EchoerClient(conn.buildClient())

  // One request, one reply.
  const reply = await rpc.Echo({ body: 'hi Ada' })
  console.log('reply:', reply.body)

  // Or stream both ways over the same socket.
  const out = messagePushable<EchoMsg>()
  out.push({ body: 'hi Bo' })
  out.end()
  for await (const msg of rpc.EchoBidiStream(out)) {
    console.log('stream:', msg.body)
  }
  // card:end

  // Close the client session and its underlying WebSocket.
  conn.close()
}

const echoServer = await startEchoServer()
try {
  await runDemo(echoServer.url)
} finally {
  await echoServer.close()
}
