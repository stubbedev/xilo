# Install

## Docker

```sh
export XILO_ADMIN_PASSWORD=$(openssl rand -hex 16)
docker run -d -p 127.0.0.1:8080:8080 -v xilo-data:/data \
  -e XILO_ADMIN_PASSWORD ghcr.io/stubbedev/xilo:latest
echo "admin password: $XILO_ADMIN_PASSWORD"
```

The port is published on loopback only. To reach the server from other machines,
put a TLS proxy in front of it rather than publishing the port.

[`examples/docker-compose.yml`](../examples/docker-compose.yml) is the same
deployment with a restart policy and a commented S3 block;
[`examples/Caddyfile`](../examples/Caddyfile) adds TLS.

## Prebuilt binary

Every release publishes static binaries for `linux` (amd64, arm64, riscv64),
`darwin` (arm64) and `freebsd` (amd64, arm64):

```sh
curl -fsSL https://github.com/stubbedev/xilo/releases/latest/download/xilo-linux-amd64.tar.gz \
  | tar -xz -C /usr/local/bin
```

## Nix

The flake ships the binary (client CLI and `xilo serve` in one), a NixOS module
and a home-manager module:

```sh
nix run github:stubbedev/xilo -- --help    # try it
nix profile install github:stubbedev/xilo  # the full binary
```

Client-only machines can install `packages.xilo-cli`: the same CLI without
`xilo serve` and the admin UI.

```sh
nix profile install github:stubbedev/xilo#xilo-cli
```

The `aarch64-darwin`, `riscv64-linux`, `x86_64-freebsd` and `aarch64-freebsd`
packages are the same Go build cross-compiled on `x86_64-linux`. Tagged releases
are in the [binary cache](#binary-cache); anything else needs an `x86_64-linux`
builder, local or remote.

On a Mac without one, use `packages.aarch64-darwin.xilo-native` or
`xilo-cli-native`. They are built on the Mac itself and are not in the binary
cache. The modules take either as their `package`:

```sh
nix profile install github:stubbedev/xilo#xilo-native
```

### Binary cache

Every release tag is built for every system above and pushed to a public xilo
cache; the substituter and key are in the [README](../README.md#nix-binary-cache).

Module usage is documented under [NixOS module](configuration.md#nixos-module) and
[home-manager module](configuration.md#home-manager-module).

## First run

`XILO_ADMIN_PASSWORD` (or `admin.password`) seeds the first user on an empty
database: username `admin`, instance role superadmin. It has to be 8 to 72 bytes
long. Once any user exists the value is ignored, so a stale environment variable
cannot reset a password, and changing it does not change yours. On
an instance with `self_service` off, boot also creates a workspace named
`admin` and makes that user its owner.

Open <http://localhost:8080/admin>, sign in, and create a cache. The same is
available from the CLI. Administrative commands run against the server's API,
so point the CLI at it once:

```sh
xilo login http://localhost:8080 --token <admin-token>
xilo cache create myteam/mycache   # prints the public key and nix.conf snippet
```

On the server itself, where `xilo.yaml` and the database live, the same
commands work directly against the local database with no login. A cache
reference always names its account, and the account is created if it does not
exist yet. A bare name is resolved against the token's account (remote) or the
instance's single account (local).
