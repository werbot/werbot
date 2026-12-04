# Contributing

## DCO

Every commit must be signed off (Developer Certificate of Origin):

```sh
git commit -s
```

## Local setup

Requirements: Go 1.27, Bun.

```sh
docker compose -f deploy/docker-compose.test.yaml up -d
make test
```

Test data for local runs: `scripts/migrate dev up` (see [docs/development.md](docs/development.md#local-test-data)).

Building from source, every test suite and the tools: [docs/development.md](docs/development.md).

Run `bun install` in `web/` before `make proto`: buf uses `web/node_modules/.bin/protoc-gen-es`.
