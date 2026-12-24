{
  lib,
  buildGo127Module,
}:

buildGo127Module {
  pname = "sync-go-version";
  version = "0.1.0";

  __structuredAttrs = true;

  src = lib.fileset.toSource {
    root = ../../.;
    fileset = lib.fileset.unions [
      ../../go.mod
      (lib.fileset.fileFilter (file: !file.hasExt "md") ./.)
    ];
  };

  vendorHash = null;

  subPackages = [ "pkgs/sync-go-version" ];

  env.CGO_ENABLED = "0";

  passthru.shared-gomod = true;

  # Do not wrap a bundled go binary onto PATH.
  # Callers pass the target go toolchain from their own Nix environment.
  meta = {
    mainProgram = "sync-go-version";
    description = "Sync go.mod and go.work versions to the active Go toolchain";
    homepage = "https://github.com/kachick/workflows";
    license = lib.licenses.mit;
  };
}
