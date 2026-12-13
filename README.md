# cfproxy

cfproxy is a forward proxy for scraping sites behind Cloudflare. It
intercepts HTTP and HTTPS traffic, caches responses, rate-limits clients,
retries through a pool of upstream proxies, and, when a Cloudflare challenge
appears, hands the domain to a browser-based solver instead of blocking the
request. Several proxy nodes and several solver workers run side by side and
share all state through Valkey or Redis, so each tier scales out on its own.

## Features

- **HTTP and HTTPS in one endpoint**: plain HTTP is forwarded directly, and
  `CONNECT` tunnels are terminated with per-host certificates so both go
  through the same pipeline.
- **Shared response cache**: eligible `GET 200` responses are cached in
  Redis with a configurable TTL that an origin `max-age` can shorten but
  never extend.
- **Distributed rate limiting**: per-client-IP fixed window or token bucket,
  shared across every proxy node.
- **Upstream failover**: round-robin proxy selection with a circuit breaker
  per upstream and capped exponential retry.
- **Cloudflare challenge handling**: `403`/`503` challenge pages are
  detected, queued for solving, and answered with `503` and `Retry-After`.
- **Solve deduplication**: one lock per domain across all nodes, so a
  challenge is solved once no matter how many clients hit it.
- **Identity binding**: cookies, user agent, and the browser's upstream
  proxy are stored together and reused together.
- **Bounded browser pool**: reusable browsers with tab limits, a waiter
  queue, and idle cleanup.
- **Dead-letter queue**: jobs that exhaust their retries are kept with their
  final error for inspection.

## Architecture

<img src="docs/diagrams/architecture.svg" alt="Architecture" width="1000">

Blue arrows are client requests, red is shared state access, dashed purple
is the asynchronous solve path, and grey is egress to upstream proxies and
origins.

Proxy nodes and solver workers are stateless. Everything they share lives in
Valkey or Redis, so any node can serve any client and any worker can take
any job.

| Component | Responsibility |
| --- | --- |
| **Proxy** (Go) | TLS interception, rate limit, cache, upstream routing, retry, challenge detection |
| **Valkey / Redis** | Cache, rate-limit counters, solve lock, job stream, clearance identities, dead letters |
| **Solver** (Node.js) | Consumes solve jobs, drives a pooled browser, stores the clearance identity |
| **Upstream proxies** | Egress IPs for proxy traffic and solver browsers, each with its own circuit breaker |

The generated certificate authority lives only in process memory and changes
on restart. Clients must trust it, or disable verification for local
testing, so cfproxy is meant for controlled clients, not as a public
transparent proxy.

### Shared state

| Key | Purpose |
| --- | --- |
| `cache:{method}:{url}` | Cacheable response with bounded TTL |
| `rl:{clientIP}` · `rl:tb:{clientIP}` | Fixed-window counter · token-bucket state |
| `solving:{domain}` | Expiring solve lock; value is the active job ID |
| `stream:solve` | Solve-job stream read by the `solvers` consumer group |
| `cookies:{domain}` | Rotating list of clearance identities |
| `retry:{jobID}` · `queue:dead` | Solver retry counter · jobs that exhausted retries |

## How it works

### Request handling

HTTP enters the pipeline directly. For HTTPS, cfproxy accepts `CONNECT`,
completes a TLS handshake with the client, and parses the decrypted
requests. Every request then goes through the same steps: rate limit by
client IP, cache lookup, route selection, and a forward with a browser-like
TLS profile. Eligible `200` responses are cached on the way back.

Cache lookup is skipped for non-`GET` requests and for requests carrying
authorization, cookies, or no-cache directives. Responses are stored only if
they are successful and free of `Set-Cookie`, `Vary`, `private`, `no-store`,
`no-cache`, or a zero max-age.

### Solving a challenge

A challenge response never holds the client connection open. cfproxy takes
`SET NX solving:{domain}` and, if it wins, adds a job to `stream:solve`. It
answers `503` with `Retry-After`; a node that loses the lock uses the
lock's remaining TTL as the delay.

A solver worker reads the job from the `solvers` consumer group and checks
that the job still owns the domain lock, so superseded jobs are acknowledged
without launching a browser. It then solves the challenge in a pooled
browser behind one upstream proxy and stores the cookies, user agent, and
that proxy under `cookies:{domain}`. Later requests for the domain are
forwarded through the same proxy with the same cookies and user agent, so
Cloudflare sees one consistent browser.

### Retry and failure

Transport failures count against the upstream that served them. Each
upstream moves `Closed → Open` after `failure_threshold` failures,
`Open → HalfOpen` after `reset_timeout`, and back to `Closed` when a probe
succeeds. Replayable requests retry with exponential backoff up to
`retry_max_delay`, and every attempt resolves the route again so another
healthy upstream can be picked. Bodies over 1 MiB that cannot be replayed
are forwarded once.

If stored clearance data was used, cfproxy retries before invalidating it
and requesting a fresh solve. A failed solve is acknowledged and requeued
under the same job ID; after `MAX_JOB_RETRIES` it moves to `queue:dead`.

| Failure | Behavior |
| --- | --- |
| Redis unavailable (rate limit) | Fails open; requests are not blocked |
| Redis unavailable (cache) | Treated as a miss; request is forwarded |
| Redis unavailable (solving) | Jobs cannot be coordinated until Redis returns |
| Upstream proxy failing | Circuit opens; traffic shifts to healthy upstreams |
| Solver crash mid-job | Message stays pending (no automatic reclaim); the lock expires after `solver.timeout` so a new job can be queued |
| Solve keeps failing | Job moves to `queue:dead` after `MAX_JOB_RETRIES` |

Not implemented: authentication, access-control lists, persistent CA
management, transparent proxying, WebSocket tunneling, distributed
circuit-breaker state, and automatic dead-letter replay.

## Deployment

`docker-compose.yml` runs three services: `valkey` (Valkey 8, 512 MB
`allkeys-lru`, persistent volume), `proxy` (port 8080, reads
`configs/config.yaml`), and `solver` (reads `solver/.env`, 256 MB
`/dev/shm`). Scale a tier by running more replicas of `proxy` or `solver`
against the same Valkey.

The proxy and solver GitHub Actions workflows run lint, tests, and build for
their own paths on every pull request to `master`.

## Getting Started

### Installation

Requirements:

- Docker with Docker Compose for the complete deployment.
- Go 1.26.1 or newer for local proxy development.
- Node.js and pnpm 10 for local solver development.
- A client such as `curl` that supports forward proxies.

```bash
git clone https://github.com/nolannguyen1212/cfproxy.git
cd cfproxy
cp configs/config.example.yaml configs/config.yaml
cp solver/.env.example solver/.env
```

### Configuration

Configure the proxy in `configs/config.yaml`:

```yaml
port: 8080

proxies:
  - http://user:pass@proxy1:8080
  - http://user:pass@proxy2:8080

solver:
  enabled: true
  timeout: 90s

redis:
  address: localhost:6379
  password: redis
  db: 1

fetch:
  timeout: 30s
  max_retries: 3
  retry_base_delay: 1s
  retry_max_delay: 8s

circuit:
  failure_threshold: 5
  reset_timeout: 30s

cache:
  enabled: true
  ttl: 5m

rate_limit:
  strategy: window
  max_requests: 30
  window: 1m
  bucket_size: 10
  refill_rate: 5
```

`strategy` accepts `window` or `token_bucket`. Fixed-window mode uses `max_requests` and `window`; token-bucket mode uses `bucket_size` and `refill_rate` in tokens per second. An empty `proxies` list enables direct origin connections. The proxy requires Redis at startup even when cache and solving are disabled.

Configure solver workers in `solver/.env`:

```dotenv
REDIS_URL=redis://:redis@localhost:6379/1
PROXY_LIST=http://user:pass@proxy1:8080,http://user:pass@proxy2:8080
HEADLESS=false
MAX_BROWSERS=3
MAX_TABS=3
IDLE_TIMEOUT=300000
CLEARANCE_TIMEOUT=30000
NAVIGATION_TIMEOUT=60000
MAX_JOB_RETRIES=3
```

Solver time values are in milliseconds. `PROXY_LIST` should correspond to the proxy routes available to cfproxy because a solved identity remains bound to the route used by its browser.

### Running Locally

Start the complete deployment:

```bash
docker compose -p cfproxy up -d
```

Verify the proxy and forward an HTTP request:

```bash
curl http://localhost:8080/healthz
curl -x http://localhost:8080 http://example.com
```

For HTTPS interception, the client must trust cfproxy's current in-memory CA. `curl -k` disables certificate verification and is suitable only for local testing:

```bash
curl -k -x http://localhost:8080 https://example.com
```

Run the components locally with Valkey or Redis already available:

```bash
make dev
```

In another terminal:

```bash
make solver-dev
```

### Testing

Run the proxy and solver test suites:

```bash
make test
```

Run each suite independently:

```bash
make test-proxy
make test-solver
```

Run all linters:

```bash
make lint
```

The proxy suite covers HTTP and HTTPS interception, cache policy, rate limiting, replay-safe retries, circuit-breaker transitions, solve locking, and Redis-backed storage. The solver suite covers queue processing, retries and dead-letter handling, browser-pool capacity, cookie persistence, and stale-job rejection.

## Learn more

Every proxy option is documented in
[configs/config.example.yaml](configs/config.example.yaml) and every solver
option in [solver/.env.example](solver/.env.example). The diagram sources
are in [docs/diagrams/](docs/diagrams/); run `make diagrams` to re-render
them.
