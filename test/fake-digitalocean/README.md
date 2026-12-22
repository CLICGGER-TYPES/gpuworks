# fake-digitalocean

A test-only DigitalOcean API with in-memory state, for test runs that rent
cloud machines without renting any. A DigitalOcean cloud account whose
endpoint is the fake creates, lists, reads, powers and deletes GPU droplets as
through the real API; no machine boots behind them. The fake is the package
`internal/testenv/fakedigitalocean`: Go tests start it in process with
`fakedigitalocean.Start` (`Server.URL`, `Account`, `Droplets`, `QueueFault`),
and this command serves the same handler as a standalone process for runs on
real hosts. Neither is part of any release package.

```sh
CGO_ENABLED=0 go build -o fake-digitalocean ./test/fake-digitalocean
./fake-digitalocean --token dop_v1_fake --listen 0.0.0.0:8891
```

It prints `serving http://<address>` when it listens. State lives in the
process: a restart starts an empty account.

## Pointing the platform at it

Add a DigitalOcean account with the fake's address as its endpoint
(`POST /api/v1/providers`, or the console's cloud account form):

```json
{"kind": "digitalocean", "name": "fake-do", "api_key": "dop_v1_fake", "endpoint": "http://<host>:8891"}
```

Rent with a region and a size the catalog sells in it, for example
`{"name": "rental-1", "region": "tor1", "extra": {"size": "gpu-4000adax1-20gb"}}`
on `POST /api/v1/providers/{id}/instances`. Sizes: `gpu-h100x1-80gb` and
`gpu-h100x8-640gb` (nyc2, tor1, atl1), `gpu-4000adax1-20gb`,
`gpu-6000adax1-48gb`, `gpu-l40sx1-48gb` (tor1, atl1), `gpu-mi300x1-192gb`
(atl1) and the plain `s-2vcpu-4gb`.

## What it answers

`GET /v2/account`, `GET|POST /v2/account/keys`, `GET|POST /v2/droplets`
(`tag_name` or `type`), `GET|DELETE /v2/droplets/{id}`, `POST /v2/droplets/{id}/actions`
(`power_on`, `power_off`, `shutdown`), `GET /v2/sizes` and
`GET /v2/kubernetes/clusters` (always empty), behind `Authorization: Bearer
<token>`.

`GET /v2/droplets` shows only non-GPU droplets unless `type=gpus` asks for the
GPU ones, as the API documents; `type` together with `tag_name`, or an unknown
type, is a 400.

Lists page as the API does (`per_page` 20 by default, at most 200,
`links.pages`, `meta.total`). A new droplet is `new`, without addresses,
until `--settle` (5s) has passed, then `active` with a public address in
203.0.113.0/24; a power action completes after the same time, and another
action while one is pending is refused. Creates are validated like the API's:
name (hostname characters), region, size, the size's regions, image (the GPU
base images and two Ubuntu images, by slug or numeric id), SSH keys by id or
fingerprint, and the account's `--droplet-limit` (25). Errors are the API's
`{"id","message","request_id"}`: 401 `Unauthorized`, 404 `not_found`,
422 `unprocessable_entity`.

Faults: `POST /_fake/faults` with
`{"status": 429, "count": 3, "method": "GET", "path": "/v2/droplets", "retry_after": "1"}`
answers the next matching requests with that status in the API's shape
(`method`, `path` prefix and `retry_after` optional); `DELETE /_fake/faults`
clears them. This endpoint is the fake's own and needs no token.
