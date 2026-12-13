<h1 align="center">Midproxy</h1>

<p align="center">
  A distributed forward proxy for scraping Cloudflare-protected sites.<br/>
  TLS interception · shared Redis cache · distributed rate limiting · async browser solving
</p>

<p align="center">
  <img alt="Go" src="https://img.shields.io/badge/proxy-Go-00ADD8?logo=go&logoColor=white">
  <img alt="TypeScript" src="https://img.shields.io/badge/solver-TypeScript-3178C6?logo=typescript&logoColor=white">
  <img alt="Valkey / Redis" src="https://img.shields.io/badge/state-Valkey%20%2F%20Redis-DC382D?logo=redis&logoColor=white">
</p>

---

## Overview

Midproxy is an HTTP/HTTPS forward proxy that detects Cloudflare challenges and coordinates browser-based clearance solving. Proxy nodes and solver workers are **stateless**: all shared state lives in Valkey/Redis, so each tier scales out independently.

- **HTTP and HTTPS** through one endpoint; `CONNECT` tunnels are terminated with generated certificates and run through the same pipeline.
- **Shared cache and rate limit** across every proxy node, keyed by URL and client IP.
- **Non-blocking solving**: a challenge enqueues a job and returns `503` + `Retry-After`; no client connection waits on a browser.
- **Identity binding**: solved cookies, user agent, and upstream proxy are reused together, so Cloudflare sees one consistent browser.
- **Fault tolerance**: per-upstream circuit breaker, capped exponential retry, dead-letter queue for failed solves.

## Architecture

<p align="center">
  <img src="docs/architecture.svg" alt="Midproxy distributed architecture" width="720">
</p>

| Tier | Role | Scaling |
| --- | --- | --- |
| **Proxy** (Go) | TLS interception, rate limit, cache, upstream routing, retry, challenge detection | Add nodes behind a load balancer; no node affinity |
| **Valkey / Redis** | Cache, rate-limit counters, solve lock, job stream, clearance identities, dead letters | Single shared instance; the only stateful component |
| **Solver** (Node.js) | Consumes solve jobs, drives a pooled browser, stores clearance identity | Add workers; the consumer group distributes jobs |
| **Upstream proxies** | Egress IPs for both proxy traffic and solver browsers | Round-robin, each with its own circuit breaker |

### Shared state

| Key | Purpose |
| --- | --- |
| `cache:{method}:{url}` | Cacheable response with bounded TTL |
| `rl:{clientIP}` · `rl:tb:{clientIP}` | Fixed-window counter · token-bucket state |
| `solving:{domain}` | Expiring solve lock; value is the active job ID |
| `stream:solve` | Solve-job stream read by the `solvers` consumer group |
| `cookies:{domain}` | Rotating list of clearance identities |
| `retry:{jobID}` · `queue:dead` | Solver retry counter · jobs that exhausted retries |

## Solving a Challenge

<p align="center">
  <img src="docs/solve-flow.svg" alt="Challenge solve flow" width="720">
</p>

Three properties make this safe across many nodes:

- **Deduplication.** `SET NX solving:{domain}` lets exactly one proxy node enqueue a job per domain. Other nodes return `Retry-After` from the lock's remaining TTL.
- **Stale-job rejection.** A worker re-checks that its job still owns the lock before opening a browser; superseded jobs are acknowledged without work.
- **Consistent identity.** Cookies, user agent, and the browser's upstream proxy are stored together, and later requests are forwarded through that same proxy.

A failed solve is acknowledged, then requeued under the same job ID. After `MAX_JOB_RETRIES` it moves to `queue:dead` with its final error.

## Request Handling

1. **Intercept.** HTTP enters the pipeline directly; HTTPS `CONNECT` is terminated with a per-host certificate from an in-memory CA.
2. **Rate limit** by client IP (fixed window or token bucket).
3. **Cache lookup** for eligible `GET` requests.
4. **Route** through a clearance-bound upstream if one exists, otherwise the next healthy upstream.
5. **Forward** with a browser-like TLS profile and capped exponential retry; every attempt re-resolves the route.
6. **Respond.** Eligible `200` responses are cached; challenge responses trigger the solve flow above.

**Caching.** Lookup is skipped for non-`GET` requests and for requests carrying authorization, cookies, or no-cache directives. Responses are stored only if successful and free of `Set-Cookie`, `Vary`, `private`, `no-store`, `no-cache`, or zero max-age. An origin `s-maxage`/`max-age` can shorten the configured TTL, never extend it.

**Upstream circuit breaker.** Each upstream moves `Closed → Open` after `failure_threshold` transport failures, `Open → HalfOpen` after `reset_timeout`, and back to `Closed` when a probe succeeds. Bodies over 1 MiB that cannot be replayed are forwarded once.

**Challenge responses.** If stored clearance was used, Midproxy retries before invalidating it and requesting a fresh solve. Without clearance, it queues a solve and returns `503` + `Retry-After`.

## Failure Behavior

| Failure | Behavior |
| --- | --- |
| Redis unavailable (rate limit) | Fails open; requests are not blocked |
| Redis unavailable (cache) | Treated as a miss; request is forwarded |
| Redis unavailable (solving) | Jobs cannot be coordinated until Redis returns |
| Upstream proxy failing | Circuit opens; traffic shifts to healthy upstreams |
| Solver crash mid-job | Message stays in the group's pending list (no automatic reclaim); the solve lock expires after `solver.timeout` so a new job can be queued |
| Solve keeps failing | Job moves to `queue:dead` after `MAX_JOB_RETRIES` |

## Scope

The generated CA exists only in process memory and changes on restart. Clients must trust it (or disable verification locally), so Midproxy is meant for controlled clients, not as a public transparent proxy.

Not implemented: authentication, access-control lists, persistent CA management, transparent proxying, WebSocket tunneling, distributed circuit-breaker state, and automatic dead-letter replay.

## Getting Started

### Installation

Requirements:

- Docker with Docker Compose for the complete deployment.
- Go 1.26.1 or newer for local proxy development.
- Node.js and pnpm 10 for local solver development.
- A client such as `curl` that supports forward proxies.

```bash
git clone https://github.com/william1nguyen/midproxy.git
cd midproxy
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

Solver time values are in milliseconds. `PROXY_LIST` should correspond to the proxy routes available to Midproxy because a solved identity remains bound to the route used by its browser.

### Running Midproxy

Start the complete deployment:

```bash
docker compose -p midproxy up -d
```

Verify the proxy and forward an HTTP request:

```bash
curl http://localhost:8080/healthz
curl -x http://localhost:8080 http://example.com
```

For HTTPS interception, the client must trust Midproxy's current in-memory CA. `curl -k` disables certificate verification and is suitable only for local testing:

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
