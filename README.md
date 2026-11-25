# tapeline

`tapeline` is a lightweight, zero-bloat Go CLI for deterministic HTTP traffic recording, strict offline replay, and terminal waterfall inspection.

## Features

- **Record (`tapeline record`)**: Local HTTP reverse proxy that forwards traffic to an upstream target, logs live 1-line request summaries, and writes a clean, Git-friendly YAML cassette with sorted header keys.
- **Safe by Default**: Automatically redacts sensitive headers (`Authorization`, `Cookie`, `Set-Cookie`, `X-Api-Key`, case-insensitively) to `[REDACTED]` unless `--no-redact` is explicitly passed.
- **Offline Replay (`tapeline replay`)**: Strict offline mock server that replays recorded exchanges deterministically by method, path, and query string (handling sequential calls to the same endpoint in recorded order), tagging hits with `X-Tapeline-Replay: hit` and returning a `404` JSON diagnostic on miss.
- **Waterfall Inspect (`tapeline inspect`)**: Renders an aligned terminal table showing index, method, path, status, latency (ms), response size (bytes), ASCII latency waterfall bars, and summary stats (total exchanges, errors, average, p50, p95, max).

## Build

Requires Go 1.22+.

```bash
CGO_ENABLED=0 go build -ldflags="-s -w" -o tapeline .
```

To embed a specific version tag at build time:

```bash
CGO_ENABLED=0 go build -ldflags="-s -w -X main.version=v0.1.0" -o tapeline .
```

## Quickstart

### 1. Check version

```bash
tapeline version
# tapeline v0.1.0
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

### 3. Replay offline

```bash
tapeline replay --cassette api.yaml --port 8080
```

Matched requests return the recorded headers, status code, body, and `X-Tapeline-Replay: hit`. Multiple recordings for the same endpoint play back in recorded order and cycle deterministically once exhausted. Unmatched requests return `404` with a structured JSON diagnostic and `X-Tapeline-Replay: miss`.

### 4. Inspect a cassette

```bash
tapeline inspect api.yaml
# or
tapeline inspect --file api.yaml
```

## Cassette Format

```yaml
version: 1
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
