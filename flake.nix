{
  inputs = {
    nixpkgs.url = "https://channels.nixos.org/nixpkgs-unstable/nixexprs.tar.zst";
    ghadiag = {
      url = "github:kachick/ghadiag";
      inputs.nixpkgs.follows = "nixpkgs";
    };
  };

  outputs =
    {
      self,
      nixpkgs,
      ghadiag,
      ...
    }:
    let
      inherit (nixpkgs) lib;
      forAllSystems = lib.genAttrs lib.systems.flakeExposed;
    in
    {
      formatter = forAllSystems (
        system:
        let
          pkgs = nixpkgs.legacyPackages.${system};
        in
        pkgs.writeShellScriptBin "dprint-fmt" ''
          exec "${lib.getExe pkgs.dprint}" fmt "$@"
        ''
      );

      packages = forAllSystems (
        system:
        let
          pkgs = nixpkgs.legacyPackages.${system};
          # Skip doc-only directories under ./pkgs without special-casing names.
          pkgDirs = lib.filterAttrs (
            name: type: type == "directory" && builtins.pathExists (./pkgs + "/${name}/package.nix")
          ) (builtins.readDir ./pkgs);
        in
        lib.fix (
          self:
          lib.mapAttrs (
            name: _: lib.callPackageWith (pkgs // self) (./pkgs + "/${name}/package.nix") { }
          ) pkgDirs
        )
      );

      devShells = forAllSystems (
        system:
        let
          pkgs = nixpkgs.legacyPackages.${system};
        in
        {
          default = pkgs.mkShellNoCC {
            env = {
              # Set NIX_PATH for nixd inlay hints
              NIX_PATH = "nixpkgs=${nixpkgs.outPath}";

              # For local development
              CGO_ENABLED = "0";
            };

            buildInputs =
              (with pkgs; [
                # https://github.com/NixOS/nix/issues/730#issuecomment-162323824
                bashInteractive
                findutils # xargs
                nixd
                go-task

                go_1_27

                dprint
                typos
                shellcheck
                zizmor
                osv-scanner
                gh-actions-lock
              ])
              ++ [
                # Use the local v2 package until https://github.com/NixOS/nixpkgs/pull/603118 is merged
                self.packages.${system}.betterleaks
                ghadiag.packages.${system}.default
              ];
          };
        }
      );
    };
}
