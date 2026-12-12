# Architecture decisions

## Event delivery and WebSocket subscriptions (#41)

The application owns the broker. Bootstrap binds it before routes register, so a worker can publish without mounting a WebSocket endpoint. The WS channel reads the same broker during build.

A local listener never implies permission to publish. A WS subscription enables publication and defines how clients obtain access. A publisher without a local subscription must explicitly list the event in `Config.Broadcast`. This list grants no client access. Dispatch checks the event name, payload type and key mode against the declarations before invoking listeners or encoding data.

Listeners run synchronously in registration order. A failure in one listener does not prevent other independent listeners or an enabled broadcast from running. Dispatch joins the errors. A failed dispatch can therefore have successful side effects, and retrying the whole operation can duplicate them.

The memory broker is process-local. [Issue #44](https://github.com/go-origo/origo/issues/44) tracks distributed delivery and separates live notifications from durable jobs and transaction handling.
