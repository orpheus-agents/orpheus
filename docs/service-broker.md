# HTTP service broker

Use a dedicated HTTPS origin for services that accept header, Bearer or Basic
authentication. The sandbox receives a signed token scoped to one session and
one service. The broker supplies the upstream credential when forwarding.

## Setup

1. Create an independent `BROKER_ENCRYPTION_KEY` for the API and broker
   with `openssl rand -base64 32 | tr '+/' '-_'`. Keep the padding.
   Store this key outside the checkout and the shared Compose environment.
   In Kubernetes, require the same Secret on API and broker pods. Keep it
   off workers. Readiness covers the process, so check forwarding to a
   database service separately. Without this key, database-backed service
   credentials are unavailable (503) while file services continue to work.
   Direct-only installations need no extra process.
2. Run `orpheus migrate up`. Share the same database and TOML between the
   API, worker and `orpheus broker`.
3. Generate a separate signing key per installation with
   `openssl rand -base64 32 | tr '+/' '-_'`. Keep the padding. Provide
   `BROKER_SIGNING_KEY` only to the worker and broker. Changing this key
   invalidates tokens held by running processes. For Compose, inject
   `BROKER_SIGNING_KEY` from outside the checkout into those two services
   only. The development API also reads the shared `.env` and mounts the
   checkout. Keep the key out of both.
4. Set `BROKER_PUBLIC_URL=https://broker.example.com` on the worker.
   Route the entire origin to the broker on port 8000. Preserve escaped
   paths and queries. Disable raw request logging and bypass all caches
   on this origin. The same URL can route to different services or sessions.
   The broker returns `Cache-Control: no-store` even for cacheable replies.
   Forward uploads as bytes arrive, flush streaming responses promptly and
   preserve response trailers. Test early replies during an unfinished upload
   both directly and through the HTTPS ingress.
   Keep port 9100 private for `/ready`, `/health` and Prometheus `/metrics`.
   Scrape each broker instance separately for request counts, latency,
   Go runtime metrics and process metrics.
   Both listeners accept the same host and port settings as `serve`.
   They close idle connections after 90 seconds. Configure your proxy to retire
   idle upstream connections sooner, for example after 60 seconds.
5. Save upstream credentials in [service settings](services.md). For
   file definitions only, provide upstream credentials to the broker as
   environment variables as in the example below. Keep their source names out
   of direct services, `HARNESS_ENV_ALLOWLIST` and manual `env_from`. A missing
   credential causes 503 for requests to that service.
6. In Kubernetes, allow at least ten seconds after the `preStop` hook for
   [shutdown](#http-boundary). For a three-second hook, use a Pod
   `terminationGracePeriodSeconds` of at least 13.

```toml
[services.helpdesk]
id = "197eeb73-6ceb-42f3-aea9-9b99b0dbbac2"
name = "Helpdesk"
description = "Read tickets and publish replies."
delivery = "broker"
broker = { auth = "header", header = "X-API-Key" }
endpoint = "https://helpdesk.example.com/api"
credentials.token = { env = "HELPDESK_TOKEN" }
environment.HELPDESK_URL = { from = "endpoint" }
```

Here the client sends the token in `X-API-Key` to
`https://broker.example.com/api`. The broker changes only the origin and
authentication. The client can access every path on the upstream host.
The broker never follows redirects. See [the HTTP boundary](#http-boundary)
before enabling automatic redirects in a client.

For `broker = { auth = "bearer" }`, use one credential and send
`Authorization: Bearer <token>`. For `broker = { auth = "basic" }`, define
`credentials.username` and `credentials.password`. The client receives
`broker` and the token respectively. Each service needs an environment
reference to `endpoint` or `endpoint.host`.

## Access and history

Access requires a ready sandbox and an active hook, harness launch (up to
five minutes) or agent execution within its deadline. If the sandbox loses
the launch acknowledgement, the process can still initialize during the
original five minutes. Reconnecting never extends that deadline.
Run-level services
apply only to the current run's before and after hooks. A copied token can
be used anywhere during authorized periods, including future runs of the
same session. Existing harness processes retain their environment.
Upstream responses may themselves expose sensitive data.

Read `GET /api/v1/sessions/{sid}/runs/{rid}/broker-requests` using the
same authorization as run details. The default `order=desc` returns the highest
request IDs first. Use `order=asc` to read from the beginning. Filter by
`service_id` or `errors_only`. Pass `next_cursor` as `cursor` with the same
order and filters. Page size defaults to 50 and accepts 1–100.

A cursor continues from the last returned ID. Concurrent requests can commit
out of ID order, even after the run ends. To keep a live view up to date,
refresh the loaded range from the first page and reconcile entries by ID.

A missing service code
means its UUID is no longer configured. The history includes query values
with recognized credentials masked. Treat search terms and other parameters
as potentially sensitive. Broker logs omit both the path and the query.
Use `broker_request_id` to find the corresponding entry in the run history.

## HTTP boundary

Send one token in the configured header or authorization scheme. Duplicate
credentials are rejected. A header configured by another service retains
its ordinary meaning when it contains no broker token. Use a dedicated API
key header to avoid collisions with client or proxy defaults.

Send tokens only to the configured HTTPS broker origin. The broker converts
same-origin redirects to paths on the broker. For other destinations, including
a different scheme or port, it returns the 3xx status and body without
`Location`. This applies to every authentication mode. Clients that need
external redirects, for example to download a file, require separate handling.
Never copy the token to another host. Configure a client redirect policy
such as [Go's CheckRedirect](https://pkg.go.dev/net/http#Client) to enforce
the same origin when using custom headers.

All services share the broker origin. The broker drops request `Cookie` and
response `Set-Cookie` headers to prevent a shared cookie jar from passing a
session between services. Use direct delivery for cookie-based clients.

The current access deadline covers uploads, informational responses and the final
flush, terminating chunk and trailers. The broker writes history asynchronously
so a slow database cannot delay HTTP message completion. A timeout
before final headers returns 504. The broker allows one second to send its
own error response. After headers the broker interrupts the stream
and records the status already sent along with the transfer error.

On shutdown the readiness probe fails immediately. After seven seconds the
broker cancels remaining streams. It drains pending history writes before
closing the database pool within the ten-second shutdown window. An interrupted transfer is recorded as a
transport error.
