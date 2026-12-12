# Architecture decisions

## Event delivery and WebSocket subscriptions (#41)

The application owns the broker. Bootstrap binds it before routes register, so a worker can publish without mounting a WebSocket endpoint. The WS channel reads the same broker during build.

A local listener never implies permission to publish. A WS subscription enables publication and defines how clients obtain access. A publisher without a local subscription must explicitly list the event in `Config.Broadcast`. This list grants no client access. Dispatch checks the event name, payload type and key mode against the declarations before invoking listeners or encoding data.

Listeners run synchronously in registration order. A failure in one listener does not prevent other independent listeners or an enabled broadcast from running. Dispatch joins the errors. A failed dispatch can therefore have successful side effects, and retrying the whole operation can duplicate them.

The memory broker is process-local. [Issue #44](https://github.com/go-origo/origo/issues/44) tracks distributed delivery and separates live notifications from durable jobs and transaction handling.

## Fanout subscription lifetime

Each caller can cancel its wait for remote setup independently. The last waiter to leave cancels the shared context. After setup succeeds, each caller owns its unsubscribe function. The last unsubscribe cancels the shared context and releases the remote subscription.

Each setup attempt owns its local subscribers. A retry can start while an abandoned remote call is still returning. Late deliveries and cleanup stay with the original attempt. Remote brokers must honor cancellation to release their setup goroutine promptly.

## Concurrent WebSocket subscriptions

Each request runs its authorizer. On one connection, requests for the same public topic and authorized key share a single broker registration and receive its result with their own request IDs. Pending registrations count toward `MaxSubscriptions`. A broker can deliver before it returns, so a push can precede the acknowledgement.

An unsubscribe that removes a pending registration cancels its context and frees the slot immediately. The pending requests receive `subscription_canceled` (category `conflict`) when setup returns. A late successful registration is released without replacing a newer subscription. Frames already queued can still arrive.
