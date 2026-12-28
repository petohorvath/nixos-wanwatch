{
  description = "nixos-wanwatch — multi-WAN monitoring and failover for NixOS";

  inputs = {
    /*
      The stable release branch, the only nixpkgs input. The other
      inputs follow it so their `lib` outputs match. CI also runs the
      checks with the project policy's stable and unstable pins by
      overriding this input (ADR-0012, ADR-0013).
    */
    nixpkgs.url = "github:NixOS/nixpkgs/nixos-26.05";

    flake-parts = {
      url = "github:hercules-ci/flake-parts";
      inputs.nixpkgs-lib.follows = "nixpkgs";
    };

    /*
      IP, CIDR, and interface-name validation used throughout `lib/`.
      To develop against a local checkout, pass
      `--override-input nix-libnet path:/absolute/path/to/nix-libnet`;
      relative paths resolve inside the store copy of this flake.
    */
    nix-libnet = {
      url = "github:petohorvath/nix-libnet/v0.2.0";
      inputs = {
        nixpkgs.follows = "nixpkgs";
        flake-parts.follows = "flake-parts";
        nix-unit.follows = "";
        treefmt-nix.follows = "";
      };
    };
  };

  outputs =
    inputs@{
      flake-parts,
      nix-libnet,
      nixpkgs,
      self,
      ...
    }:
    let
      # The revision linked into wanwatchd for `wanwatch_build_info`,
      # for both the `packages` output and the module's default
      # package. A dirty tree has only a dirty short revision, and a
      # source without Git metadata has none.
      revision = self.shortRev or self.dirtyShortRev or "unknown";
    in
    flake-parts.lib.mkFlake { inherit inputs; } {
      # The daemon and the NixOS module are Linux-only.
      systems = [
        "x86_64-linux"
        "aarch64-linux"
      ];

      # Development outputs and their inputs evaluate in a separate
      # partition, so consumers lock only runtime inputs.
      imports = [ flake-parts.flakeModules.partitions ];

      partitions.dev = {
        extraInputsFlake = ./dev/_inputs;
        module = ./dev;
      };

      partitionedAttrs = {
        checks = "dev";
        devShells = "dev";
        formatter = "dev";
        tests = "dev";
      };

      perSystem =
        { pkgs, ... }:
        {
          packages = import ./packages {
            inherit pkgs revision;
            # The version comes from `lib/default.nix`, its single source.
            inherit (self.lib) version;
          };
        };

      flake = {
        lib = import ./lib {
          inherit (nixpkgs) lib;
          libnet = nix-libnet.lib.withLib nixpkgs.lib;
        };

        nixosModules = {
          default = flake-parts.lib.importApply ./nixos/module.nix {
            wanwatch = self.lib;
            inherit revision;
          };
          wanwatch = self.nixosModules.default;
          telegraf = flake-parts.lib.importApply ./nixos/telegraf.nix { wanwatch = self.lib; };
        };
      };
    };
}
