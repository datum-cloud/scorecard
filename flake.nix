{
  description = "Scorecard CLI tool";

  inputs = {
    nixpkgs.url = "github:NixOS/nixpkgs/nixos-unstable";
    flake-utils.url = "github:numtide/flake-utils";
  };

  outputs = { self, nixpkgs, flake-utils }:
    flake-utils.lib.eachDefaultSystem (system:
      let
        pkgs = nixpkgs.legacyPackages.${system};
      in
      {
        devShells.default = pkgs.mkShell {
          buildInputs = [
            pkgs.go
          ];

          shellHook = ''
            export GOPATH="$HOME/go"
            export PATH="$GOPATH/bin:$PATH"
          '';
        };

        packages.default = pkgs.buildGoModule {
          pname = "scorecard";
          version = "0.1.0";
          src = ./.;
          vendorHash = "sha256-U7MiiTxl1dtumdik0HDjsSvlB6eYj685os4ZA9NACzc=";
        };
      }
    );
}
