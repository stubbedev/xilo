<h1>
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/brand/banner-dark.svg">
    <img alt="xilo" src="docs/brand/banner-light.svg" width="640">
  </picture>
</h1>

[![CI](https://github.com/stubbedev/xilo/actions/workflows/ci.yml/badge.svg)](https://github.com/stubbedev/xilo/actions/workflows/ci.yml)
[![coverage](https://img.shields.io/endpoint?url=https%3A%2F%2Fraw.githubusercontent.com%2Fstubbedev%2Fxilo%2Fmaster%2F.github%2Fbadges%2Fcoverage.json)](https://github.com/stubbedev/xilo/actions/workflows/ci.yml)
[![release](https://img.shields.io/github/v/release/stubbedev/xilo)](https://github.com/stubbedev/xilo/releases/latest)

A self-hosted [Nix binary cache](https://nix.dev/manual/nix/latest/store/types/http-binary-cache-store)
in a single Go binary. One static executable is the server, the admin dashboard and
the push client. It needs no other services.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/screenshots/dashboard-dark.png">
  <img alt="The xilo dashboard: dedup ratio, storage, caches and tokens" src="docs/screenshots/dashboard-light.png">
</picture>

## Why xilo

- **One binary, no dependencies.** SQLite or PostgreSQL for metadata, local disk or any
  S3-compatible bucket for data.
- **Deduplicated storage.** Content-defined chunking (FastCDC) shares bytes across every
  path and every cache, and compresses them with zstd at rest.
- **Fast pushes.** The client uploads only the chunks the server is missing, and can skip
  paths an upstream cache such as `cache.nixos.org` already signed.
- **Safe by default.** Tokens are scoped to a single cache and revoked immediately.
  Signing keys never leave the server, and incomplete data fails with an error instead
  of a truncated download.
- **Multi-tenant.** Workspaces, organizations, roles, quotas and optional self-service
  signup.
- **A real dashboard.** Caches, tokens, users, live status and an activity log, in six
  languages, light and dark.

## Quick start

Run the server:

```sh
export XILO_ADMIN_PASSWORD=$(openssl rand -hex 16)
docker run -d -p 127.0.0.1:8080:8080 -v xilo-data:/data \
  -e XILO_ADMIN_PASSWORD ghcr.io/stubbedev/xilo:latest
echo "admin password: $XILO_ADMIN_PASSWORD"
```

Open <http://localhost:8080/admin>, sign in as `admin`, then create a cache and a push
token. On the cache's page you can copy the setup snippets.

Push to it:

```sh
xilo login http://localhost:8080 --token <token>
xilo push myteam/mycache ./result
```

Pull from it by adding the cache to `nix.conf`. `xilo use myteam/mycache` adds it for you:

```
extra-substituters = http://localhost:8080/c/myteam/mycache
extra-trusted-public-keys = localhost/myteam/mycache-1:<public-key>
```

Prebuilt binaries, the Nix flake, and the NixOS and home-manager modules are covered in
[Install](docs/install.md).

### Nix binary cache

Every release is built for `x86_64-linux`, `aarch64-linux`, `aarch64-darwin`,
`riscv64-linux`, `x86_64-freebsd` and `aarch64-freebsd` and pushed to a public xilo
cache, so a flake pinned to a release tag (`github:stubbedev/xilo/<tag>`) installs
without compiling anything:

```nix
nix.settings = {
  extra-substituters = [ "https://xilos.dev/c/stubbedev/main" ];
  extra-trusted-public-keys = [ "xilos.dev/stubbedev/main-1:397R6S49v/FSvP+mZ3HlKrVN1KXhgzHIEIHxA/UuG6Y=" ];
};
```

`nix run` and `nix profile install` against the flake offer the cache on their own,
through its `nixConfig`.

### Upgrading from 2.0.5 or older

2.0.6 contains security fixes. Most servers upgrade without any other step. These setups
need a change first:

- **NixOS or home-manager with a secret in `settings`** (admin password, `database.salt`,
  SMTP password, S3 secret key, a database URL with a password): the build now refuses it.
  Move it to `services.xilo.environmentFile`, or with home-manager to the environment of
  `xilo serve`, under its [variable name](docs/configuration.md#environment-variables).
  Keep the value of the salt: a different one cannot decrypt the stored signing keys.
- **`--config` or `XILO_CONFIG` naming a file that does not exist**: xilo stops with an
  error instead of using the defaults. Correct the path or remove the setting.
- **Commands run where `./xilo.yaml` or `./data` belongs to another user**, such as root
  running `xilo gc` in the service user's directory: they are refused. Run them as that
  user, or name the location with `--config`, `XILO_CONFIG` or `XILO_DATA_DIR`.
- **The admin UI over plain HTTP behind a proxy that rewrites `Host`**: sign-in and every
  other form answer 403. Pass the original host on (nginx:
  `proxy_set_header Host $http_host;`) or use HTTPS.

The SQLite file is also no longer readable by every user on the machine. If backups run as
another user, add that user to the file's group.

## Screenshots

<table>
  <tr>
    <td width="50%">
      <picture>
        <source media="(prefers-color-scheme: dark)" srcset="docs/screenshots/cache-dark.png">
        <img alt="A cache page with its dedup ratio and nix.conf, flake and CLI setup snippets" src="docs/screenshots/cache-light.png">
      </picture>
      <p align="center"><b>Cache</b>: dedup and setup snippets</p>
    </td>
    <td width="50%">
      <picture>
        <source media="(prefers-color-scheme: dark)" srcset="docs/screenshots/status-dark.png">
        <img alt="The status page: health, uptime, hit rate and live request, latency, throughput and storage charts" src="docs/screenshots/status-light.png">
      </picture>
      <p align="center"><b>Status</b>: live health and traffic</p>
    </td>
  </tr>
  <tr>
    <td width="50%">
      <picture>
        <source media="(prefers-color-scheme: dark)" srcset="docs/screenshots/activities-dark.png">
        <img alt="The activity log of every admin and API change, filterable by method and status" src="docs/screenshots/activities-light.png">
      </picture>
      <p align="center"><b>Activities</b>: every admin and API change</p>
    </td>
    <td width="50%">
      <picture>
        <source media="(prefers-color-scheme: dark)" srcset="docs/screenshots/console-dark.png">
        <img alt="The instance console listing every workspace with its storage and lifecycle controls" src="docs/screenshots/console-light.png">
      </picture>
      <p align="center"><b>Console</b>: every workspace on the instance</p>
    </td>
  </tr>
</table>

## Performance

<!-- perfchart:compare -->
Same machine, same closure (93 paths, 646 MB of NAR), same load script. GitHub ubuntu-latest runner, 2 cores, 2026-12-23.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/perf/compare-dark.svg">
  <img alt="Bar charts comparing xilo with other self-hostable Nix caches on 8 measures, xilo highlighted. The table below holds every number." src="docs/perf/compare-light.svg">
</picture>

Each chart has its own scale. A missing bar is a target that does not do that thing, not a zero.

Stored on disk: a host store keeps the closure unpacked, a cache stores it compressed.

<details>
<summary>The same numbers as a table</summary>

| Measure | xilo | attic | harmonia | nix-serve-ng | Garage + nix copy |
|---|--:|--:|--:|--:|--:|
| narinfo throughput (requests/s, higher is better) | **5,724/s** | 1,112/s | 3,968/s | 1,521/s | 2,031/s |
| NAR pull throughput (MB/s, higher is better) | **682 MB/s** | 74 MB/s | **682 MB/s** | 11 MB/s | — |
| Memory under pull load (peak RAM in use, lower is better) | 68 MiB | 238 MiB | 24 MiB | 23 MiB | **20 MiB** |
| CPU per MB/s served (% of a core per MB/s, lower is better) | **0.24** | 2.10 | 0.29 | 10.4 | — |
| Cold push of the closure (seconds, lower is better) | **4.3 s** | 9.4 s | — | — | 97.5 s |
| Repeat push of the closure (seconds, lower is better) | **0.1 s** | 0.7 s | — | — | **0.1 s** |
| Stored on disk (bytes for this closure) | 226 MB | 212 MB | 655 MB | 655 MB | 157 MB |
| Image or closure to deploy (bytes, lower is better) | **12 MB** | 87 MB | 78 MB | 219 MB | 28 MB |

Bold is the best value of a measure that has a better direction; — is a target that does not do that thing.

</details>
<!-- /perfchart:compare -->

CI measures these numbers and commits them; none are typed in by hand.
[Benchmarks](docs/benchmarks.md) explains the method, and
[Features](docs/features.md) compares xilo with the alternatives feature by feature.

## Documentation

| | |
|---|---|
| [Install](docs/install.md) | Docker, binaries, Nix flake, first run |
| [Usage](docs/usage.md) | pulling, pushing, GitHub Actions, CLI, tokens, organizations |
| [Configuration](docs/configuration.md) | config file, environment, S3, PostgreSQL, NixOS and home-manager modules, TLS |
| [Operations](docs/operations.md) | garbage collection, quotas, fsck, backups, upgrades, metrics |
| [Features](docs/features.md) | the full feature list and a comparison with other caches |
| [Benchmarks](docs/benchmarks.md) | how xilo compares with other caches, and the regression gate |
| [How it works](docs/architecture.md) | request path and what a push avoids doing |
| [Development](docs/development.md) | dev shell, recipes, UI stack, test suites |

## Development

```sh
nix develop    # go, templ, air, just, golangci-lint, ...
just dev       # live-reload server with demo data on :8090 (admin / demo-demo)
just check     # everything CI runs
```

Run `just` to list every recipe. [Development](docs/development.md) has the rest, including
the UI stack and the test suites. [RELEASING.md](./RELEASING.md) covers releases and
[SECURITY.md](./SECURITY.md) covers vulnerability reports.

## License

[MIT](./LICENSE)
