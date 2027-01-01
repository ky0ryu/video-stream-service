# video-stream-service

## Endpoints

- `POST /upload` - multipart `file`, optional `title` and `description`. Answers `201` with `Location: /videos/<id>`.
- `GET /videos/:id` - the video's state and, once it is ready, its `playlist` address.
- `GET /videos/:id/files/:name` - the `.m3u8` playlist and `.ts` segments.

Playback is public. Upload is not: it spends disk and a 90-minute worker lane, so it
needs a bearer token and is rate limited per client.

## Ingest settings

| Variable | Default | Meaning |
| --- | --- | --- |
| `INGEST_TOKEN` | empty | Bearer token `POST /upload` requires. Empty means upload answers `503`, never anonymous. |
| `INGEST_RATE_RPS` | `1` | Uploads a client may start per second, burst of 5. `0` turns the throttle off. |
| `TRUSTED_PROXY_CIDRS` | empty | IPs or CIDR blocks whose `X-Forwarded-For` may be believed. Empty trusts none, so the limit keys on the real peer address. |

```sh
openssl rand -base64 48 | tr -dc 'A-Za-z0-9' | head -c 24   # a token

curl -H "Authorization: Bearer $INGEST_TOKEN" \
     -F file=@clip.mp4 -F title="First clip" \
     http://localhost:8080/upload
```

`title` is capped at 200 characters, `description` at 2000 (characters, not bytes).
Above the rate the answer is `429` with a `Retry-After`.

`docker-compose.yml` publishes `8080` on every interface. If something else is your
public entry point, bind it to loopback instead: `"127.0.0.1:8080:8080"`.

## Tests

```sh
go test ./...                            # unit and route tests, no services needed
go test -tags=integration ./internal/api # needs a running API; API_URL to point elsewhere, INGEST_TOKEN to authenticate
```
