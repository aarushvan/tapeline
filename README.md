# tapeline

`tapeline` is a lightweight, zero-bloat Go CLI for deterministic HTTP traffic recording, strict offline replay, and terminal waterfall inspection.

## Features

- **Record (`tapeline record`)**: Local HTTP reverse proxy that forwards traffic to an upstream target, logs live 1-line request summaries, and writes a clean, Git-friendly YAML cassette with sorted header keys.
- **Safe by Default**: Automatically redacts sensitive headers (`Authorization`, `Cookie`, `Set-Cookie`, `X-Api-Key`, case-insensitively) to `[REDACTED]` unless `--no-redact` is explicitly passed.
- **Offline Replay (`tapeline replay`)**: Strict offline mock server that replays recorded exchanges deterministically by method, path, and query string (handling sequential calls to the same endpoint in recorded order), tagging hits with `X-Tapeline-Replay: hit` and returning a `404` JSON diagnostic on miss.
- **Waterfall Inspect (`tapeline inspect`)**: Renders an aligned terminal table showing index, method, path, status, latency (ms), response size (bytes), ASCII latency waterfall bars, and summary stats (total exchanges, errors, average, p50, p95, max).
- **Schema & Latency Diff (`tapeline diff`)**: Compares two cassettes route-by-route for added/removed endpoints, status code changes, JSON response schema drift (added keys, removed keys, type changes), and latency deltas, with optional `--json` output and `--fail-on-drift` CI gate.
- **Local Web UI (`tapeline ui`)**: Serves an embedded single-page loopback inspector (`127.0.0.1`) with request filtering, formatted JSON request/response panes, waterfall bars, and live cassette diff comparison.

## Build

Requires Go 1.22+.

```bash
CGO_ENABLED=0 go build -ldflags="-s -w" -o tapeline .
```

To embed a specific version tag at build time:

```bash
CGO_ENABLED=0 go build -ldflags="-s -w -X main.version=v0.2.0" -o tapeline .
```

## Quickstart

### 1. Check version

```bash
tapeline version
# tapeline v0.2.0
```

### 2. Record traffic

```bash
tapeline record --target http://localhost:3000 --port 8080 --out api.yaml
```

Pass `--no-redact` to disable default sensitive header redaction:

```bash
tapeline record --target http://localhost:3000 --port 8080 --out api.yaml --no-redact
```

Press `Ctrl+C` (`SIGINT`/`SIGTERM`) to stop the proxy and write the deterministic YAML cassette to disk.
Streaming HTTP responses are forwarded as they arrive. The cassette stores each complete response body in memory, including binary bodies.

### 3. Replay offline

```bash
tapeline replay --cassette api.yaml --port 8080
```

Matched requests return the recorded headers, status code, body, and `X-Tapeline-Replay: hit`. Multiple recordings for the same endpoint play back in recorded order and cycle deterministically once exhausted. Unmatched requests return `404` with a structured JSON diagnostic and `X-Tapeline-Replay: miss`.
Escaped paths are matched distinctly, so `/files/a%2Fb` and `/files/a/b` can replay different responses. Cassettes that predate `escaped_path` use the standard URL encoding of their stored path.

### 4. Inspect a cassette

```bash
tapeline inspect api.yaml
# or
tapeline inspect --file api.yaml
```

### 5. Diff two cassettes for schema and latency drift

```bash
tapeline diff old.yaml new.yaml
```

Emit structured JSON or fail CI when breaking status/schema drift is detected:

```bash
tapeline diff old.yaml new.yaml --json
tapeline diff old.yaml new.yaml --fail-on-drift
```

### 6. Launch the embedded loopback web UI

```bash
tapeline ui api.yaml --port 8788
```

Include `--compare` to inspect schema and latency drift live in the browser:

```bash
tapeline ui old.yaml --compare new.yaml --port 8788
```

## Cassette Format

```yaml
version: "1"
target: http://localhost:3000
recorded_at: "2026-11-25T16:30:00Z"
exchanges:
  - timestamp: "2026-11-25T16:30:01.123456Z"
    method: POST
    path: /v2/orders
    query: env=prod
    request_headers:
      Authorization: "[REDACTED]"
      Content-Type: application/json
      X-Api-Key: "[REDACTED]"
    request_body: '{"sku":"tape-1","qty":3}'
    status_code: 201
    response_headers:
      Content-Type: application/json
      Set-Cookie: "[REDACTED]"
    response_body: '{"id":"ord_1"}'
    latency_ms: 4.1
```

## License

Dual-licensed under either the MIT License ([LICENSE-MIT](LICENSE-MIT)) or the Apache License, Version 2.0 ([LICENSE-APACHE](LICENSE-APACHE)), at your option.
