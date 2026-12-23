# Both modules refuse a secret in `settings`, through the real option wiring.
{
  inputs,
  lib,
  self,
  ...
}: let
  allowed = [
    {}
    {admin.password = "";}
    {database.url = "postgres://xilo@db.internal/xilo";}
    {
      storage.s3 = {
        bucket = "b";
        access_key = "id";
      };
      storages.cold.backend = "s3";
    }
  ];
  refused = [
    {admin.password = "x";}
    {database.salt = "x";}
    {smtp.password = "x";}
    {storage.s3.secret_key = "x";}
    {storages.cold.s3.secret_key = "x";}
    {database.url = "postgres://xilo:x@db.internal/xilo";}
    {database.url = "postgres://db.internal/xilo?password=x";}
  ];

  stubs = {lib, ...}: {
    options = {
      assertions = lib.mkOption {type = lib.types.listOf lib.types.unspecified;};
      home.packages = lib.mkOption {type = lib.types.listOf lib.types.package;};
      xdg.configFile = lib.mkOption {type = lib.types.attrsOf lib.types.unspecified;};
    };
  };
in {
  perSystem = {
    pkgs,
    system,
    ...
  }: let
    failing = evaluated: option: lib.filter (a: !a.assertion && lib.hasPrefix option a.message) evaluated.config.assertions;
    modules = {
      nixos = settings:
        failing (inputs.nixpkgs.lib.nixosSystem {
          inherit system;
          modules = [
            self.nixosModules.default
            {
              services.xilo = {
                enable = true;
                inherit settings;
              };
            }
          ];
        }) "services.xilo.settings.";
      home-manager = settings:
        failing (lib.evalModules {
          specialArgs = {inherit pkgs;};
          modules = [
            stubs
            self.homeModules.default
            {
              programs.xilo = {
                enable = true;
                inherit settings;
              };
            }
          ];
        }) "programs.xilo.settings.";
    };
    wrong = lib.concatLists (lib.mapAttrsToList (name: refusals:
        map (s: "${name} refuses ${builtins.toJSON s}") (lib.filter (s: refusals s != []) allowed)
        ++ map (s: "${name} accepts ${builtins.toJSON s}") (lib.filter (s: lib.length (refusals s) != 1) refused))
      modules);
  in {
    checks = lib.optionalAttrs pkgs.stdenv.hostPlatform.isLinux {
      module-secrets =
        if wrong == []
        then pkgs.runCommandLocal "module-secrets" {} "touch $out"
        else throw (lib.concatStringsSep "\n" wrong);
    };
  };
}
