# HTTP Routes

An a2a-serve agent serves these routes on every listener, and a relay serves the [relay routes](#relay-routes).

| Route | |
| --- | --- |
| `GET /`, `GET /.well-known/agent-card.json`, `GET /.well-known/agent.json` | the agent card, without a token, which names the `pairing` bearer scheme where callers need a pairing: on the local URL, on the private URL with `--private-allow-incoming paired`, and on the public URL unless `--public-allow-incoming anyone`. On the public URL it also names the [sign-in scheme](#sign-in-schemes) |
| `GET /healthz` | `{"status": "ok"}`, without a token |
| `POST /` | A2A JSON-RPC |
| other paths | A2A HTTP+JSON (REST) |
| `POST /pair` | exchange a pairing code for a caller or node token |
| `/.well-known/oauth-protected-resource`, `/.well-known/oauth-authorization-server`, `/oauth/…` | Google sign-in on the public URL, when `--allow-email` is set |
| `/hitl/<token>` | answer a question in a browser |
| `/inspect/…` | the owner's web inspector (`a2a-serve inspect`); on the local listener, and on the private listener of a tailnet |
| `/n/<node>/…` | webhook nodes. The card of a node is public only if the node is [advertised](../guide/webhook-nodes.md#advertised-pairings); other cards go to callers who may call the node |
| `/mailbox/api/…` | the node API used by `a2a-serve mailbox` |
| `GET /skill.md`, `GET /mailbox/skill.md` | skills for agents calling this one (the `a2a skill` of the server's `a2a`), and for nodes |
| `GET /download/a2a`, `GET /download/a2a-serve` | the server's `a2a` and `a2a-serve` binaries, for nodes |

The A2A routes serve A2A protocol version 1.0. Clients send `A2A-Version: 1.0` with each request. A request without the header asks for version 0.3 and fails with `requested "0.3", served "1.0"`.

## Sign-in schemes

On the public URL, the agent card names a `google` scheme when sign-in is on. It is an alternative to pairing, so the card's security requirements are `[{pairing}, {google}]`.

| Settings | `google` scheme | Client flow |
| --- | --- | --- |
| `--allow-email` | `openIdConnect` with `https://accounts.google.com/.well-known/openid-configuration` | Google sign-in with the shared app, then the token exchange at `/oauth/token` |
| `--allow-email`, `--google-client-id`, `--google-client-secret` | `oauth2` authorization code flow with PKCE: `authorizationUrl` `<url>/oauth/authorize`, `tokenUrl` `<url>/oauth/token`, `oauth2MetadataUrl` `<url>/.well-known/oauth-authorization-server` | a loopback redirect against the agent |
| neither | none | `a2a-serve pair join` |

With the shared app, the client puts `nonce = base64url(SHA-256(<agent URL>))` in its Google sign-in request, with the agent URL's trailing slash removed. It then sends the ID token to `/oauth/token` with `grant_type=urn:ietf:params:oauth:grant-type:token-exchange`, `subject_token=<ID token>` and `subject_token_type=urn:ietf:params:oauth:token-type:id_token`. The agent checks the nonce and returns its own access token.

Every agent without an app of its own accepts ID tokens of the shared app. The nonce binds an ID token to one agent, so that agent can't replay it at another. Google drops the nonce from refreshed ID tokens, so the client exchanges the ID token once and uses the agent's token from then on. With the owner's own app, the agent refuses the token exchange with `unsupported_grant_type`, and the Google ID token stays in the agent, which needs no binding. Tokens issued before through the shared app keep working.

With the owner's own app, the agent's redirect to the client carries `iss=<agent URL>` (RFC 9207), and its metadata sets `authorization_response_iss_parameter_supported`. The client checks `iss` so that another server can't relay this agent's sign-in as its own. `/oauth/authorize` and `/oauth/token` accept an RFC 8707 `resource` parameter that names the agent URL and refuse any other with `invalid_target`. Clients may leave `resource` out.

## Browser requests

State-changing requests (any method except `GET`, `HEAD` and `OPTIONS`) to the A2A routes, `/pair`, `/n/…` and `/mailbox/api/…` need `Content-Type: application/json` or `application/a2a+json`, or the `A2A-Version` header. Others get 415. A browser sends such a request to another site only after a CORS preflight, and the server allows CORS only for the agent card.

The agent card and the cards of nodes allow pages of any origin to read them. Their responses carry `Access-Control-Allow-Origin: *` and allow no credentials. The server answers a CORS preflight (`OPTIONS`) for them with `204`, so a page can send headers such as `A2A-Version` with the request.

On every route, the server refuses state-changing requests that a browser marks as cross-site, with `Sec-Fetch-Site` or an `Origin` that doesn't match the host. They get 403. The forms of `/hitl/<token>` and the inspector rely on this check, and the inspector's forms also carry a CSRF token.

## Request limits

Each listener handles at most 1024 requests at once, including open streams. It answers requests over this limit with 503 and `Retry-After`.

`/pair`, `/oauth/…`, `/hitl/<token>` and `/gossip…` on the private listener serve callers before they authenticate. They share 256 of those slots, and one client may hold 32 of them. The server tells clients apart as it does for failed pairing attempts. Callers that the relay doesn't identify count only toward the 256 shared slots, and the relay limits each of their addresses to 8 open requests to these routes ([relay routes](#relay-routes)). A request over the client's limit gets 429, and a request over the shared limit gets 503. Both carry `Retry-After`.

`/download/…` serves callers before they authenticate too, from slots of its own: 8 downloads at once on each listener, and 2 from one client. Callers that the relay doesn't identify count only toward the 8. A download over a limit waits up to 30 seconds for a slot, then gets 503 with `Retry-After`. A download must finish within 10 minutes, and each 64 KiB of it within 1 minute. The server then closes the connection.

On the A2A routes, `/n/…` and `/mailbox/api/…`, a request takes a slot of its caller's role once the caller authenticates, before the server reads the body. Members share 512 slots of each listener, and guests share 128. The owner's requests count only toward the listener's limit, so members and guests always leave the owner at least 128 slots. A request over its role's slots gets 503 with `Retry-After` and the error `the server is busy; try again later`, which the A2A routes and `/n/…` send as an A2A error. One member may hold only part of the members' slots ([limits](limits.md#requests)). A request over that part gets 429 with `Retry-After` and the error `you have too many requests open at once; close one or try again later`.

| Route | Largest body | Time to send the body |
| --- | --- | --- |
| `POST /pair`, `/hitl/<token>` | 4 KiB | 10 seconds in total |
| `POST /oauth/token` | 64 KiB | 10 seconds in total |
| A2A routes, `/n/…`, `POST /mailbox/api/tasks/<id>/events` | 32 MiB | 30 seconds without progress |

A body over the limit gets 413. When the time runs out, the request fails and the server closes the connection. The timeouts end once the body is read, so a response stream that follows can stay open. On the A2A routes, `/n/…` and `/mailbox/api/…`, the server also limits the time to write a response ([limits](limits.md#requests)). A stream has no limit in total and stays open while the client reads it. When the time runs out, the server closes the connection.

## Message and response limits

The A2A routes and `/n/…` limit the parts of a message, its text and data, its metadata, and its `extensions` and `referenceTaskIds`. File and data parts count toward the parts. The text parts and the JSON of the data parts count together, and the metadata of the message and its parts counts together. The largest request body bounds the files. [Limits](limits.md#messages) lists the values. A message over a limit gets an invalid params error (JSON-RPC `-32602`, REST 400) that names the limit. A message with a null part gets the same error.

A node's reply to a task has the same limits. Its text, parts and artifacts count as one message. A reply over a limit gets 400 with an error that names the limit.

A response returns at most 100 history messages of a task when the request sets `historyLength`. A larger `historyLength` counts as 100.

| Method | History without `historyLength` |
| --- | --- |
| `SendMessage` | none |
| `SendStreamingMessage` | the whole history |
| `GetTask` | the whole history |
| `ListTasks` | none |

`ListTasks` cuts each part longer than 16 KiB. A text part keeps its first 16 KiB, and a file or data part becomes a text note. The note names the task, and `GetTask` returns the whole part.

## Errors

The A2A routes and `/n/…` answer 401, 403 and 413 with A2A errors, so that A2A clients show the server's message. `POST /` answers with a JSON-RPC error and `"id": null`, and the REST paths answer with a `google.rpc.Status`. The error's `google.rpc.ErrorInfo` carries the A2A reason:

| Status | JSON-RPC code | REST status | Reason |
| --- | --- | --- | --- |
| 401 | -31401 | `UNAUTHENTICATED` | `UNAUTHENTICATED` |
| 403 | -31403 | `PERMISSION_DENIED` | `UNAUTHORIZED` |
| 413 | -32600 | `INVALID_ARGUMENT` | `INVALID_REQUEST` |

The other routes answer errors with a JSON body `{"error": "<message>"}`. Two errors come from Go's HTTP server and have a plain text body: 404 for a path that no route serves, and 403 for a cross-site request.

## Signatures and headers

The server wakes a webhook node with a POST signed in `X-A2A-Serve-Signature: t=<unix time>,v1=<hex HMAC-SHA256 of "<t>.<body>">`. The key is the hex HMAC-SHA256 of `a2a-serve wake signing key` under the node token, so a node checks wakes with its token alone, using `a2a-serve mailbox verify`. Retries of a wake keep its `X-A2A-Serve-Wake` ID. Calls between agents carry `X-A2A-Serve-Hops`, the number of servers a call passed through. A call with a count of 1 or more gets at most the member role. Such a call also carries `X-A2A-Serve-Caller`, an opaque ID of the person the call is for: up to 64 letters, digits, `-` and `_`. The calling server derives it with HMAC-SHA256 of the called agent's name and the person under a secret key of its own. It stays the same for one person, differs between called agents and says nothing about who the person is. The receiving server runs the calls of each ID in a separate agent process and never uses it to decide access. It ignores a malformed ID and a call with no hop count.

## Relay routes

A relay that `a2a-serve relay run` runs serves these routes on its port.

| Route | |
| --- | --- |
| `GET /.well-known/a2a-serve-relay` | the relay's versions, and whether people may sign in: `{"a2a_serve": "<version>", "agentmesh": "<version>", "signin": true}`. A SLIM relay answers `{"a2a_serve": "<version>", "backend": "slim", "slim": "<version>", "signin": false}` |
| `/a2a-serve/control/…` | the relay's control API: `GET status`, `POST invites`, `GET members`, `POST members/remove`. It needs the admin token as a bearer token. After a wrong token, the next wrong tokens get 429 with `Retry-After` for 1 to 10 seconds |
| `/a2a-serve/signin/…` | the relay's identity provider, an OpenID Connect issuer at `<relay-url>/a2a-serve/signin` with the client ID `a2a-serve`: `GET .well-known/openid-configuration`, `GET jwks`, the device flow (RFC 8628) at `POST device/authorize` and `POST token`, which also takes the `refresh_token` grant, and the pages people sign in on: `GET device`, `GET callback` and `POST approve`. ID tokens are signed with EdDSA and last an hour. 404 when sign-in is off |
| `/admin/…`, `POST` and `PUT /policies`, `/console/…`, `/metrics` | 404 |
| other paths | Agent Mesh's control plane, routers and ingress, such as `/info`, `/register`, `/refresh`, `/readyz` and `/ingress/…`, with the path cleaned of dot segments. They answer 503 while the relay starts. `CONNECT`, `TRACE` and other methods that Agent Mesh doesn't serve get 405 |

The relay handles at most 1024 requests at once. One client may have 64 open requests to Agent Mesh, WebSockets of agents included. Of these, 8 may go to the routes where agents serve callers before they authenticate: `/pair`, `/oauth/…`, `/hitl/…` and `/download/…` under an agent's public URL. The control API and sign-in share 256 slots, and one client may hold 32 of them. One client may send 1 request a second, with bursts of 10, to `/register`, `/enroll` and `/enroll/status`, where agents join the relay and sign in. Agent Mesh admits 10 of these a second for the whole relay. One client may send 20 requests a second, with bursts of 100, to the public URLs of each agent under `/ingress/…`, and 60 a second, with bursts of 300, to the public URLs of all agents together. The relay reads the agent's peer ID in any of the forms Agent Mesh accepts. Requests to `/ingress/…` paths that name no agent share the client's limit for one agent. A peer ID longer than 512 characters gets 400. The enrollment limit and the client-wide ingress limit each track up to 10,000 clients, and the ingress limit for each agent tracks up to 10,000 pairs of a client and an agent. A limit forgets an entry once its burst refills, at most twice the time a full refill takes. While a limit is full, it doesn't limit the rate of clients it doesn't track; the limits on open requests still apply to them. A request over the client's limit gets 429, and a request over a shared limit gets 503. Both carry `Retry-After`. A sign-in body may have 64 KiB and must arrive within 10 seconds. A body sent to `/register`, `/enroll` or `/enroll/status` may have 1 MiB, and one sent to a SLIM relay's `/slim/enroll` 4 KiB. Both must arrive within 10 seconds.

The relay tells clients apart by their address. A connection from the relay's machine or a private network, such as one from cloudflared, a reverse proxy or Cloud Run, counts as a proxy. The client is then the last address in `X-Forwarded-For` that isn't on the relay's machine or a private network. Clients behind a proxy that doesn't set the header, or that connects from a public address, share one limit. Agents behind one NAT share one limit too, and so do IPv6 clients in one /64 network.
