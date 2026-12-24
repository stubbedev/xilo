{
  inputs,
  lib,
  self,
  withSystem,
  ...
}: let
  builder = "x86_64-linux";
  goTargets = {
    aarch64-darwin = {
      GOOS = "darwin";
      GOARCH = "arm64";
    };
    riscv64-linux = {
      GOOS = "linux";
      GOARCH = "riscv64";
    };
    x86_64-freebsd = {
      GOOS = "freebsd";
      GOARCH = "amd64";
    };
    aarch64-freebsd = {
      GOOS = "freebsd";
      GOARCH = "arm64";
    };
  };

  mkXilo = {
    client,
    goFor,
    pkgs,
  }:
    (pkgs.buildGoModule.override {go = goFor pkgs;}) {
      pname =
        if client
        then "xilo-cli"
        else "xilo";
      version = "0-unstable-${self.shortRev or "dirty"}";
      src = lib.fileset.toSource {
        root = ../.;
        fileset = lib.fileset.difference (lib.fileset.gitTracked ../.) (
          lib.fileset.unions [
            ../flake.nix
            ../flake.lock
            ../nix
          ]
        );
      };
      vendorHash = "sha256-o9HNzNXlwlMLJfOUJengyLJtDCJef6m/rYhZLpQ5YpM=";
      proxyVendor = true;
      subPackages = ["cmd/xilo"];
      tags = lib.optional client "noserver";
      overrideModAttrs = _: _: {preBuild = "";};
      preBuild = lib.optionalString (!client) ''
        GOOS="" GOARCH="" go build -o "$TMPDIR/templ" github.com/a-h/templ/cmd/templ
        "$TMPDIR/templ" generate
      '';
      env.CGO_ENABLED = 0;
      ldflags = ["-s" "-w" "-X main.version=${self.shortRev or "dev"}"];
      meta = {
        description =
          if client
          then "Self-hosted Nix binary cache (client CLI only)"
          else "Self-hosted Nix binary cache";
        homepage = "https://github.com/stubbedev/xilo";
        mainProgram = "xilo";
      };
    };

  crossCompile = target: drv:
    drv.overrideAttrs (old: {
      env = old.env // target;
      doCheck = false;
      postBuild = ''
        mv "$GOPATH/bin/${target.GOOS}_${target.GOARCH}"/* "$GOPATH/bin/"
        rmdir "$GOPATH/bin/${target.GOOS}_${target.GOARCH}"
      '';
    });

  variants = build: {
    xilo = build false;
    xilo-cli = build true;
  };
in {
  perSystem = {
    goFor,
    pkgs,
    system,
    ...
  }: let
    native = variants (client: mkXilo {inherit client goFor pkgs;});
    cross = withSystem builder (args:
      variants (client:
        crossCompile goTargets.${system} (mkXilo {
          inherit client;
          inherit (args) goFor pkgs;
        })));
    hasPrebuiltGo = inputs.devtools.packages ? ${system};
    built =
      if goTargets ? ${system}
      then cross // lib.optionalAttrs hasPrebuiltGo (lib.mapAttrs' (name: lib.nameValuePair "${name}-native") native)
      else native;
  in {
    packages = built // {default = built.xilo;};
  };
}
