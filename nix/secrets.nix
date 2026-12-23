# Settings that hold a secret, and the assertions refusing them: both modules
# render `settings` into the world-readable Nix store.
{
  lib,
  option,
  settings,
}: let
  s3 = path: env: {
    path = path ++ ["s3" "secret_key"];
    inherit env;
  };
  secrets =
    [
      {
        path = ["admin" "password"];
        env = "XILO_ADMIN_PASSWORD";
      }
      {
        path = ["database" "salt"];
        env = "XILO_SALT";
      }
      {
        path = ["smtp" "password"];
        env = "XILO_SMTP_PASSWORD";
      }
      (s3 ["storage"] "XILO_S3_SECRET_KEY")
    ]
    ++ map (name: s3 ["storages" name] "XILO_STORAGE_<NAME>_S3_SECRET_KEY") (lib.attrNames (settings.storages or {}));

  databaseURL = lib.attrByPath ["database" "url"] "" settings;
  authority = lib.head (lib.splitString "/" (lib.last (lib.splitString "://" databaseURL)));
  hasPassword =
    (lib.hasInfix "@" authority && lib.hasInfix ":" (lib.head (lib.splitString "@" authority)))
    || lib.hasInfix "password=" databaseURL;

  refuse = path: env: "${option}.${lib.concatStringsSep "." path} would put a secret in the world-readable Nix store; set ${env} in the environment instead.";
in
  map ({
    path,
    env,
  }: {
    assertion = lib.attrByPath path "" settings == "";
    message = refuse path env;
  })
  secrets
  ++ [
    {
      assertion = !hasPassword;
      message = refuse ["database" "url"] "XILO_DATABASE_URL";
    }
  ]
