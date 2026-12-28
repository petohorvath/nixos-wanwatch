# The dev partition: the formatter, development shells, checks, and the
# nix-unit `tests` output. The root flake publishes these outputs from
# this partition.
{ inputs, self, ... }:
{
  imports = [
    inputs.nix-unit.modules.flake.default
    # Sets `formatter` and adds the `treefmt` check.
    inputs.treefmt-nix.flakeModule
  ];

  perSystem =
    {
      config,
      pkgs,
      system,
      ...
    }:
    {
      treefmt.imports = [ ./treefmt.nix ];

      devShells = {
        default = pkgs.callPackage ./shell.nix {
          treefmtShell = config.treefmt.build.devShell;
        };
        review = pkgs.callPackage ./review-shell.nix { };
      };

      checks = import ./checks.nix {
        inherit inputs pkgs;
        packages = self.packages.${system};
      };

      # The `nix-unit` check runs these suites in a fixed-output sandbox:
      # root inputs come from the store, and dev/_inputs/ sources load from
      # their lock.
      nix-unit = {
        package = pkgs.nix-unit;
        inputs = builtins.intersectAttrs (import ../flake.nix).inputs inputs;
        allowNetwork = true;
        enableSystemAgnostic = false;
        tests = {
          unit = import ../tests/unit { inherit (inputs) nix-libnet nixpkgs; };
          integration = import ../tests/integration {
            inherit (inputs) nix-libnet nixpkgs self;
            inherit system;
          };
        };
      };
    };
}
