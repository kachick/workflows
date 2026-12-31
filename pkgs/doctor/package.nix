{
  lib,
  buildGo127Module,
}:

buildGo127Module {
  pname = "doctor";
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

  subPackages = [ "pkgs/doctor" ];

  # Signals tests that non-Go repo assets (.github/workflows) are excluded from the source fileset
  preCheck = ''
    export MINIMIZED_ASSETS=1
  '';

  env.CGO_ENABLED = "0";

  passthru.shared-gomod = true;

  meta = {
    mainProgram = "doctor";
    description = "Check caller repositories against kachick/workflows best practices";
    homepage = "https://github.com/kachick/workflows";
    license = lib.licenses.mit;
  };
}
