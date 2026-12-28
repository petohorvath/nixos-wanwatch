{
  description = "Development inputs for nixos-wanwatch";

  inputs = {
    nix-unit = {
      url = "github:nix-community/nix-unit";
      inputs = {
        nixpkgs.follows = "";
        treefmt-nix.follows = "";
        nix-github-actions.follows = "";
      };
    };
    treefmt-nix = {
      url = "github:numtide/treefmt-nix";
      inputs.nixpkgs.follows = "";
    };
    # Used only by the nftzones-integration VM scenario.
    nix-nftypes = {
      url = "github:petohorvath/nix-nftypes/v0.2.0";
      flake = false;
    };
    nixos-nftzones = {
      url = "github:petohorvath/nixos-nftzones/v0.1.0";
      flake = false;
    };
  };

  outputs = _: { };
}
