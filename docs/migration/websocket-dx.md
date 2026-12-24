# WebSocket callback registration and application Sender

Controllers can register `r.WS(path, callback, options...)` in `RegisterRoutes`.
`r.Group` supports the same operation. Group prefixes, the HTTP global prefix,
and `api.WebSocketInterceptors` apply. Paths remain static. HTTP GET routes and OpenAPI
resources cannot overlap a WebSocket endpoint. WebSocket callbacks are excluded
from the HTTP OpenAPI document.

The callback runs once per incoming message, after upgrade. It accepts
`context.Context` or `spine.WebSocketCtx`, `ws.ConnectionID` and explicit
`input.Message[T]` parameters, and returns only errors. Use `Message[DTO]` for
JSON objects and `Message[[]byte]` for raw text or binary bytes. Read the decoded
value through `.Value`. Plain DTO parameters in new callbacks are rejected.
`PreMessage` runs before decoding and the registered validator receives the DTO,
not its wrapper. Existing `app.WebSocket().Register` method expressions remain
available for migration.

```go
func (c *ChatController) RegisterRoutes(r *api.Registry) {

    r.WS("/ws", func(ctx context.Context, id ws.ConnectionID, message input.Message[ChatMessage]) error {
        return c.service.Send(ctx, id.Value, message.Value)
    })

}
```

Spine supplies one `ws.Sender` to the DI container before resolving controllers.
Do not register a Sender constructor. Services receive it in their Constructor.
It is available from HTTP, WebSocket handlers and independent background work.
It addresses existing connections by their opaque connection ID. It never opens
connections or broadcasts implicitly. IDs are process-local connection handles,
not authenticated user identities; the application authorizes recipient selection.

```go
type ChatService struct { sender ws.Sender }
func (*ChatService) Constructor(sender ws.Sender) *ChatService {
    return &ChatService{sender: sender}
}
// After serializing the application's event:
// return s.sender.Send(ctx, connectionID, ws.TextMessage, payload)
```

Send accepts text and binary frames, serializes writes on each connection and
waits for the platform write result. Success does not acknowledge client receipt
or client application processing. Errors and cancellation can follow a completed
write, so retrying can duplicate messages. Do not mutate payload during Send.
The call context controls admission and waiting for the connection's write lock.
The native write deadline is the earlier of the call deadline and server
WriteTimeout. An already-running native write without context cancellation
support completes under that deadline; canceling one caller does not close the
shared target connection.

Unknown and disconnected IDs return `ws.ErrConnectionNotFound`. Application
shutdown rejects new sends with `ws.ErrSenderClosed`; native failures remain
observable. A canceled request only affects its send call. Background work uses
its own context and must be canceled and awaited by its owner. Existing
`ws.Send(ctx, ...)` remains a connection-local migration API; a missing sender
now returns ErrConnectionNotFound instead of reporting success.

## Register WebSocket interceptors

Implement `core.WebSocketInterceptor` for frame hooks and register the type in
`app.Constructor(...)` with `constructor.Interceptor(...)` (or `constructor.Custom(...)`).
Pass a type marker (`&Auth{}` or `(*Auth)(nil)`) to
`api.WebSocketInterceptors((*Auth)(nil))` on a WebSocket route or group, or register it globally
with `app.WebSocketInterceptor(&Auth{})`. The hook methods are `PreMessage`,
`PostMessage`, `BeforeMessageCompletion` and `AfterMessageCompletion`.

```go
var auth *Auth
r.WS("/ws", func(ctx spine.WebSocketCtx, msg input.Message[ChatMessage]) error {
    principal, _ := ctx.Get("principal")
    return c.service.Handle(ctx, principal, msg.Value)
}, api.WebSocketInterceptors(auth))
```

The runtime gives the hooks and the handler the same `spine.WebSocketCtx` for
a frame. A hook can call `ctx.Set("principal", principal)` in `PreMessage`.
The handler can read it with `Get` when it declares `spine.WebSocketCtx`.
Handlers that only need cancellation can continue to declare `context.Context`.

The runtime runs global `PreMessage` hooks before route hooks, then decodes and
validates the arguments. It runs completion hooks before clearing the frame
store and canceling the frame context. HTTP handlers use `spine.Ctx`, and
event consumers use `spine.EventCtx`.

To migrate a shared global interceptor in an app with WebSocket routes, register
its HTTP hooks with `app.InterceptorFor(boot.InterceptorHTTP, ...)` and register
its frame hooks with `app.WebSocketInterceptor(...)`. Prepare rejects the old
shared scope on such apps. Use `api.Interceptors(...)` on HTTP routes.

A connection context lives until disconnect. Each received frame gets a child
context canceled after completion hooks. Decoded DTOs and raw byte inputs are
independent copies of runtime-owned bytes. Handlers may retain their own decoded
data, but background work needs its owner's context. The legacy `ws.Send(ctx,...)`
compatibility capability is revoked at message completion; injected `ws.Sender`
can send with a background owner's context while the target connection is active.

## Register upgrade interceptors

Implement `core.WebSocketUpgradeInterceptor` to inspect a connection request
before the HTTP upgrade and register it in `app.Constructor(...)`. Apply it on a route or group with
`api.WebSocketUpgradeInterceptors((*Auth)(nil))`, or register it globally with
`app.WebSocketUpgradeInterceptor(&Auth{})`.

```go
func (*Auth) BeforeUpgrade(ctx context.Context, request ws.Handshake, meta core.HandlerMeta) error {
    return authenticate(ctx, request.Header("Authorization"))
}

r.WS("/ws", c.onMessage,
    api.WebSocketUpgradeInterceptors((*Auth)(nil)),
    api.WebSocketInterceptors((*MessageRateLimit)(nil)),
)
```

Either option can be registered on its own. For each connection attempt, the
runtime reserves a slot and calls the global upgrade hooks before the route
hooks. If a hook returns an error, the runtime sends an HTTP rejection. The
runtime cancels the hooks' context as soon as the check finishes. On success,
the adapter upgrades the connection using a separate context. The message
hooks run for frames received after the upgrade.

Rename existing `PreHandshake` methods to `BeforeUpgrade` and register them
explicitly. Prepare rejects legacy `PreHandshake` methods on message
interceptors so an authentication hook cannot be skipped during migration.

A runnable echo and HTTP-push example is in
[cmd/reference/websocket](../../cmd/reference/websocket/main.go). From
`cmd/reference`, run `go run ./websocket`. Open a local same-origin page, then:

```js
const socket = new WebSocket("ws://localhost:8080/ws");
socket.onopen = () => socket.send(JSON.stringify({ text: "hello" }));
socket.onmessage = event => console.log(JSON.parse(event.data));
```

The first reply contains `connectionId`. POST `{"text":"push"}` to
`/push/<connectionId>` to send to that same connection from an HTTP request.
