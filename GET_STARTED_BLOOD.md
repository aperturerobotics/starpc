# Getting Started with starpc in Blood

This guide defines a service, implements it and calls it in Blood.

## Prerequisites

- **Blood** 0.0.19 or later, or [our fork](https://github.com/s4wave/blood) from `6b300cba`
- **protoc**
- **Go**, to install the service generator

Add starpc and Blood's Protobuf runtime to `package.blood`, then run `blood pkg lock`:

```blood
Package {
    name: "greeter"
    deps: [
        Dep { name: "proto", source: .Blood, caps: [] }
        Dep {
            name: "starpc"
            source: .Git { url: "https://github.com/aperturerobotics/starpc", branch: "master", path: "blood" }
            caps: [.Scheduler]
        }
    ]
}
```

## Defining a Service

Create `greeter.proto`:

```protobuf
syntax = "proto3";
package greeter;

service Greeter {
  rpc Greet(HelloRequest) returns (HelloReply);
  rpc GreetAll(stream HelloRequest) returns (stream HelloReply);
}

message HelloRequest {
  string name = 1;
}

message HelloReply {
  string message = 1;
}
```

## Generating Code

Blood's own generator, `bproto`, writes the messages to `greeter.pb.blood`. The starpc plugin writes the service to `greeter_srpc.pb.blood`:

```bash
go install github.com/aperturerobotics/starpc/cmd/protoc-gen-starpc-blood@latest
protoc --starpc-blood_out=. greeter.proto
```

For the service `Greeter`, the plugin generates:

- `GreeterServer`, the service that you implement with a layer
- `GreeterMux`, the layer that routes calls to `GreeterServer`
- `GreeterClient`, which has one function for each method
- `GreeterGreetAllCall` and `GreeterGreetAllStream`, the two sides of the streaming method

## Implementing the Server

```blood
namespace greeter

/// Greeting greets each name it receives.
pub layer Greeting: GreeterServer {
    /// greet answers one name.
    fn greet(move request: HelloRequest) -> HelloReply fails { starpc.Error } {
        if request.name.is_empty() { fail starpc.Error.from_message("name is empty") }
        HelloReply { message: "hello ${request.name}" }
    }

    /// greet_all answers each name until the client completes.
    fn greet_all(move stream: GreeterGreetAllStream) fails { starpc.Error } {
        while stream.recv()? is .Some(request) {
            stream.send(HelloReply { message: "hello ${request.name}" })?
        }
    }
}
```

The layer may declare `needs`, for example to read files or wait. If the client cancels, `recv` and `send` fail with `Canceled` and any `std.tasks.sleep` in the method ends early.

## Calling the Service

A client hands one end of each call to an accept channel, and `starpc.serve` runs the calls that arrive there. This test connects the two in memory:

```blood
namespace greeter

/// greet_both makes a unary call and a streaming call.
priv fn greet_both(client: starpc.Client) -> Vec<str> fails { starpc.Error } {
    let greeter = GreeterClient.new(client)
    let messages: Vec<str> = [greeter.greet(HelloRequest { name: "Ada" })?.message.clone()]

    // Closing the call releases it, and cancels it if the client had not completed.
    let call = greeter.greet_all()?
    defer GreeterGreetAllCall.close(move call)
    call.send(HelloRequest { name: "Bo" })?
    call.close_send()
    while call.recv()? is .Some(reply) { messages.push(reply.message.clone()) }
    messages
}

test "greets over both calls" {
    provide { std.tasks.Tasks.Deterministic, std.tasks.SimClock, starpc.Mux.Empty, GreeterMux, Greeting } {
        let accept = std.sync.Channel.unbounded<starpc.Conduit>()
        let client = starpc.Client.new(accept.sink(), 0)
        scope {
            let server = fork { starpc.serve(accept) }
            let messages = try greet_both(client)
            std.sync.Channel.close(accept)
            std.tasks.Task.join_ok(move server)
            assert messages == .Ok(["hello Ada", "hello Bo"])
        }
        starpc.Client.close(move client)
        std.sync.Channel.close_drain(move accept) { move c => starpc.Conduit.close(move c) }
    }
}
```

To serve several services, list each generated `Mux` layer after `starpc.Mux.Empty`.

## Connecting a Transport

Each call needs its own bidirectional byte stream, such as a Yamux stream:

- **On the client:** receive a `Conduit` from the channel that the client dials, open a byte stream, and run `pump_frames`.
- **On the server:** make a pair with `Conduit.pair` for each byte stream, send one end to the accept channel, and run `pump_frames` on the other.

`pump_frames` reads chunks of bytes from one channel and writes frames to another, in the format that every starpc implementation uses. [`blood/echo/pipe.blood`](./blood/echo/pipe.blood) does both over stdin and stdout.

A forked task can capture a `Channel` or a `Sink`, but not a `Conduit`, `Client` or `Canceler`. Send those through a channel instead.
