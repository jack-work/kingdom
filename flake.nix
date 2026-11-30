{
  description = "kingdom: a roster of figaro roles, the engine that renders it, and figaro-apply";

  inputs = {
    nixpkgs.url = "github:NixOS/nixpkgs/nixos-unstable";

    flake-parts = {
      url = "github:hercules-ci/flake-parts";
      inputs.nixpkgs-lib.follows = "nixpkgs";
    };

    import-tree.url = "github:vic/import-tree";

    home-manager = {
      url = "github:nix-community/home-manager";
      inputs.nixpkgs.follows = "nixpkgs";
    };
  };

  outputs =
    inputs:
    let
      lockGate = import ./lib/lock-gate.nix { inherit (inputs.nixpkgs) lib; };
    in
    assert lockGate.assertGithubOnlyLock (builtins.fromJSON (builtins.readFile ./flake.lock));
    inputs.flake-parts.lib.mkFlake { inherit inputs; } (inputs.import-tree ./modules);
}
