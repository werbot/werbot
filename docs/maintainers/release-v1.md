# Release v1.0.0

Owner checklist for the first stable release `v1.0.0`. Run the steps in order. Every step has a check. Nothing here is automated: tags, images and registry entries cannot be taken back.

State at the start:

- The phase 3 work is on `phase-3` in PR #452 (base `main`).
- `release.yml` runs on every `v<major>.<minor>.<patch>` tag, with or without a suffix. It accepts a tag only when its commit is in the history of `origin/main`. Merge first, tag second.
- `.goreleaser.yaml` sets `release.prerelease: auto`: a tag with a suffix (`v1.0.0-rc.1`) makes a pre-release, `v1.0.0` makes a normal release. The `smoke` job expects exactly that.
- The image gets the tag `latest` only for a release without a suffix (`dockers_v2` in `.goreleaser.yaml`). A plain `v0.x.y` tag would get it too; `0.x` is not supported from `v1.0.0` on, so no new `0.x` release is planned (owner decision).
- The order is: release candidate `v1.0.0-rc.1`, then `v1.0.0` on the same commit.

Tools: `gh`, `git`, `docker` with Compose v2, `go`, `bun`, `syft` (SBOM of `make release-snapshot`; CI pins v1.56.0), `cosign`, `mcp-publisher`.

## 1. Version bump on the PR

- [ ] Before the merge, commit the version bump to `phase-3` through the PR. The quick start, the registry entry and the demo must name the tag that will exist.

| File | Change |
| --- | --- |
| `README.md` | quick start `export WERBOT_VERSION=v0.1.1` → `v1.0.0` |
| `docs/install.md` | quick start `export WERBOT_VERSION=v0.1.1` → `v1.0.0`; drop "there is no `latest` tag before 1.0"; archive examples `werbot_0.1.1_linux_amd64.tar.gz` (no `v`, "Binary" section) → `werbot_1.0.0_linux_amd64.tar.gz` |
| `docs/gateway.md` | `export WERBOT_VERSION=v0.1.1` → `v1.0.0` |
| `docs/configuration.md` | `WERBOT_VERSION` example `v0.1.1` → `v1.0.0` |
| `deploy/.env.example`, `deploy/docker-compose.yaml`, `deploy/docker-compose.gateway.yaml`, `deploy/docker-compose.cluster.yaml` | example `v0.1.1` → `v1.0.0` |
| `server.json` | `version` `1.0.0`, `identifier` `ghcr.io/werbot/werbot:v1.0.0` |
| `deploy/demo/demo.sh`, `deploy/demo/docker-compose.yaml`, `deploy/demo/README.md` | default and run examples `v0.2.0` → `v1.0.0`; the cast line stays (the cast shows `v0.2.0`) |

Check: `git grep -nE '0\.1\.1|0\.2\.0' -- README.md docs deploy server.json ':!docs/maintainers'` prints only the cast line of `deploy/demo/README.md`. The pattern has no `v`: it also finds archive names and `server.json` `version`.

Between the `v1.0.0-rc.1` tag and the `v1.0.0` tag the quick start on `main` names a tag that does not exist yet. Keep that window short: tag `v1.0.0` on the same day as the candidate passes.

## 2. CI on PR #452

- [ ] Wait for all checks on the PR head with the version bump.

```sh
gh pr checks 452 --watch
```

Required green: every check context of `.github/workflows/ci.yml`, matrix jobs with each part.

- `changes`, `go-checks`, `deps`, `windows`, `web`, `bench`, `e2e`, `e2e-network`, `e2e-sso`, `e2e-audit`, `e2e-vault`, `compat`, `upgrade`, `e2e-sshd`, `release-snapshot`
- `go-tests (app 1/4)`, `go-tests (app 2/4)`, `go-tests (app 3/4)`, `go-tests (app 4/4)`, `go-tests (rest)`
- `fuzz (1/4)`, `fuzz (2/4)`, `fuzz (3/4)`, `fuzz (4/4)`
- `databases (postgres)`, `databases (mysql)`, `databases (redis)`, `databases (mongo)`, `databases (es)`
- `e2e-cluster (1/4)`, `e2e-cluster (2/4)`, `e2e-cluster (3/4)`, `e2e-cluster (4/4)`
- `redteam (go)`, `redteam (p3)`, `redteam (p3-export)`, `redteam (sso)`

CodeQL has no workflow file in the repo: check that the repository setting runs it on the PR.

Check: `gh pr checks 452` shows no `fail`, no `pending` and no `skipping` for the jobs above.

## 3. Local gates

Run on the PR head. `make test` needs the dev database.

```sh
git fetch origin && git switch phase-3 && git pull --ff-only
make dev-db
go mod tidy -diff
go mod tidy -modfile=tools/go.mod -diff
go tool -modfile=tools/go.mod sqlc diff
go tool -modfile=tools/go.mod buf lint
make api-breaking
make deps
make lint
make test
go test ./test/parity/
make release-check
make release-snapshot
make site
```

Check: both `go mod tidy -diff` and `sqlc diff` print nothing; `make deps` reports no vulnerability and no licence outside the allowed list; every other command exits 0. `go test ./test/parity/` proves the parity table and the failure matrix ([parity.md](parity.md)).

When the SSH library (`golang.org/x/crypto`) was updated since the last release, also run the gateway window-heap measurement on a load host: `WINDOWHEAP=1 go test ./internal/gateway/ -run TestWindowCapHeapWithinKOfWire`. It is skipped in the normal pass because it allocates and measures heap. It confirms `windowCapPerChannel` still holds for the library version; if it fails, revisit that constant.

## 4. Manual checks

### 4.1 L5 and L6 on Linux

The trial runs on the owner's Linux host (decision O2). It is a release gate: no tag without it. Stand and budgets: [test/load/README.md](../../test/load/README.md#l6-phase-3-budgets).

```sh
ulimit -n 65536
make load LOAD_TESTS='L5 L6'
```

Check: every `RESULT | L5 | ...` and `RESULT | L6 | ...` line ends with `PASS`, and the exit code is 0.

- A skip is not a pass. `VaultConnect` skips when OpenBao is slower than its precondition (kv get p99 ≤ 20 ms): rerun until the precondition holds and the row passes.
- A missed budget goes to the owner stage with a profile. The thresholds are not raised.
- A smaller run on a small host is allowed only with the same budgets; write the arguments in the results.

Record host, date, commit, command and the `RESULT` lines in [L6 stand and results](../../test/load/README.md#l6-stand-and-results) (L5 in [L5 stand and results](../../test/load/README.md#l5-stand-and-results)). Commit them to the PR before the merge. You need them for the release notes.

### 4.2 `--vnet` on macOS

CI does not cover macOS. Follow [Manual check on macOS](../vnet.md#manual-check-on-macos), steps 1 to 5, with a build of the PR head (`make build`, then `sudo bin/werbot connect --vnet`).

Check: step 4 leaves no `/etc/resolver/<org>.werbot` and no `100.64.0.1` in `ifconfig`; step 5 shows your user as owner of every profile file.

## 5. Merge PR #452

- [ ] Take the PR out of draft and merge it into `main`.

```sh
gh pr ready 452
gh pr merge 452 --merge
git fetch origin
git merge-base --is-ancestor phase-3 origin/main && echo merged
```

Check: `merged` (after a squash merge check `gh pr view 452 --json state --jq .state` is `MERGED` and use the merge commit below). CI on `main` is green: `gh run list --branch main --workflow ci --limit 1`.

## 6. Release candidate `v1.0.0-rc.1`

```sh
git switch main && git pull --ff-only
git tag -a v1.0.0-rc.1 -m "Release candidate 1"
git push origin v1.0.0-rc.1
gh run watch "$(gh run list --workflow release --commit "$(git rev-parse HEAD)" --limit 1 --json databaseId --jq '.[0].databaseId')"
```

Jobs: `web`, `release` (govulncheck, GoReleaser, cosign, SBOM, image push), `smoke` (signature checks, compose quick start, Playwright).

The run appears a few seconds after the push. If `gh run watch` gets no run id, repeat the command.

Check:

- All three jobs are green.
- `gh release view v1.0.0-rc.1 --json isPrerelease --jq .isPrerelease` prints `true`.
- `latest` did not move: `docker buildx imagetools inspect ghcr.io/werbot/werbot:latest` fails (no tag yet).
- The upgrade from the beta works on the candidate tree: `git switch --detach v1.0.0-rc.1 && make e2e-upgrade UPGRADE_FROM=v0.2.0`, then `git switch main`. Path: [Upgrade from the beta](../upgrading.md#upgrade-from-the-beta).

A failed candidate: fix on `main` through a PR, then tag `v1.0.0-rc.2`. Never reuse a tag.

## 7. Tag `v1.0.0`

Tag the commit of the last green candidate (replace `rc.1` if there was a later one).

```sh
git tag -a v1.0.0 -m "Werbot 1.0" "v1.0.0-rc.1^{commit}"
git push origin v1.0.0
gh run watch "$(gh run list --workflow release --branch v1.0.0 --limit 1 --json databaseId --jq '.[0].databaseId')"
```

`--branch v1.0.0` selects the run of this tag: the commit already has the run of the candidate.

Check:

- All three jobs of `release.yml` are green.
- `gh release view v1.0.0 --json isPrerelease,assets --jq '.isPrerelease, (.assets | length)'` prints `false` and `14` (6 archives, 6 SBOM files, `checksums.txt`, `checksums.txt.sigstore.json`).
- `latest` is this release: the `Digest` of `docker buildx imagetools inspect ghcr.io/werbot/werbot:latest` equals the one of `ghcr.io/werbot/werbot:v1.0.0`.

## 8. Verify the release

`smoke` checks the same things, but check by hand from a clean directory. Commands: [docs/security.md](../security.md#verifying-releases); this checklist pins the exact tag.

```sh
mkdir -p /tmp/werbot-rel && cd /tmp/werbot-rel
gh release download v1.0.0 -R werbot/werbot -p checksums.txt -p checksums.txt.sigstore.json -p 'werbot_1.0.0_linux_amd64.tar.gz' -p 'werbot_1.0.0_linux_amd64.tar.gz.sbom.json'
cosign verify-blob \
  --bundle checksums.txt.sigstore.json \
  --certificate-identity https://github.com/werbot/werbot/.github/workflows/release.yml@refs/tags/v1.0.0 \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  checksums.txt
sha256sum --check --ignore-missing checksums.txt   # macOS: shasum -a 256 --check --ignore-missing checksums.txt
cosign verify \
  --certificate-identity https://github.com/werbot/werbot/.github/workflows/release.yml@refs/tags/v1.0.0 \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  ghcr.io/werbot/werbot:v1.0.0
docker buildx imagetools inspect ghcr.io/werbot/werbot:v1.0.0 --format '{{ json .SBOM }}'
docker run --rm ghcr.io/werbot/werbot:v1.0.0 version
docker inspect ghcr.io/werbot/werbot:v1.0.0 --format '{{ index .Config.Labels "io.modelcontextprotocol.server.name" }}'
```

Check: `Verified OK`, `werbot_1.0.0_linux_amd64.tar.gz: OK`, `The cosign claims were validated`, a non-empty SBOM JSON, `werbot 1.0.0 (commit ...`, and `io.github.werbot/werbot`. A pull without `docker login` works.

## 9. After the tag

- [ ] API base: `make api-breaking` now compares with `tag=v1.0.0` (`git describe --tags --abbrev=0 --match 'v1.*'` prints `v1.0.0`). From now on an incompatible change of `werbot.v1` fails it ([api-stability.md](../api-stability.md)).
- [ ] Branch protection of `main`: make every job of step 2 a required status check, plus CodeQL.

```sh
gh api repos/werbot/werbot/branches/main/protection --jq '.required_status_checks.contexts'
```

Check: the list has every check context of step 2 and CodeQL.

## 10. Publish to the MCP Registry

Only after step 8: the registry needs the image. `server.json` names `ghcr.io/werbot/werbot:v1.0.0` and version `1.0.0` (step 1). Log in as in [the beta checklist](beta-release.md#9-publish-to-the-mcp-registry): a classic token with `read:org` only, deleted afterwards.

```sh
read -rs GH_PAT && mcp-publisher login github --token "$GH_PAT"; unset GH_PAT
mcp-publisher validate
mcp-publisher publish
mcp-publisher logout
```

Check: `curl -fsS 'https://registry.modelcontextprotocol.io/v0.1/servers?search=werbot'` lists `io.github.werbot/werbot` version `1.0.0`. A published version cannot be changed.

## 11. Deploy the docs site

Same day as the tag. Follow [Deploy the docs site](beta-release.md#10-deploy-the-docs-site) with `make site SITE_REF=v1.0.0` and the commit message `📚 docs(site): publish v1.0.0`.

Check: `gh api repos/werbot/werbot/pages --jq .status` prints `built`; `curl -fsSI https://docs.werbot.com/` returns `200`; the pages `api-stability`, `upgrading` and `databases` open.

## 12. Release notes

`gh release edit v1.0.0 --notes-file notes.md`. Put these in the notes:

- First line: `Werbot 1.0`.
- Versioning: semantic versioning from `v1.0.0`, `werbot.v1` is frozen ([api-stability.md](../api-stability.md)); gateways N or N-1 ([upgrading.md](../upgrading.md#versioning-1x)).
- Support: the `0.x` releases are not supported from `v1.0.0` on ([security.md](../security.md#supported-versions)). Upgrade path: [Upgrade from the beta](../upgrading.md#upgrade-from-the-beta).
- Phase 3 pages: [databases.md](../databases.md), [mcp-remote.md](../mcp-remote.md), [mcp-proxy.md](../mcp-proxy.md), [vault.md](../vault.md), [audit-export.md](../audit-export.md), [ssh-ca.md](../ssh-ca.md), [failure-modes.md](../failure-modes.md), [scaling.md](../scaling.md).
- Breaking changes: copy them from [upgrading.md](../upgrading.md#release-notes).
- Known limits: the L5 and L6 results of step 4.1 with the host they ran on, and every row the owner accepted by profile.
- Verification: link [docs/security.md](../security.md#verifying-releases).

## sdk v1 freeze

The Go SDK freezes with the first release tag of phase 4 ([sdk.md](../sdk.md)).

- [ ] Before the tag: `docs/sdk.md` on the release commit has the second line `Status: v1 (frozen)` and `make sdk-apidiff` prints `sdk-apidiff: sdk v1 is not frozen in any tag yet`.
- [ ] After the tag: `make sdk-apidiff` compares `sdk`, `sdk/gateway`, `sdk/secrets`, `sdk/audit` and `sdk/recordings` with that tag and prints `sdk-apidiff: 5 packages compatible with <tag>`. From now on a removed or changed export, or a method added to an interface modules implement, fails it.
- [ ] Branch protection of `main`: add the `sdk-apidiff` job to the required status checks (as in step 9).

## Owner decisions (2026-11-14)

- The image tag `latest` goes only to releases without a suffix. A candidate never moves it.
- `0.x` is not supported from `v1.0.0` on. The rule "current and previous minor release" applies from `1.1` on.

## Rollback

- Never move, delete or re-push a tag. Never overwrite an image tag (`latest` moves only with the next release without a suffix).
- A bad candidate: fix on `main`, tag the next `-rc.N`, repeat steps 6 to 7.
- A bad `v1.0.0`: fix on `main` through a PR, tag `v1.0.1`, repeat steps 6 to 12 for it. Add a warning at the top of the bad release's notes.
- A bad registry entry: publish a new version with a new `server.json`.
- A bad site deploy: build and upload the previous ref again, `make site SITE_REF=<previous tag>`.
