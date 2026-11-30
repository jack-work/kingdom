{
  perSystem =
    { config, pkgs, ... }:
    {
      packages.figaro-apply = pkgs.callPackage ../tools/figaro-apply { };

      formatter = pkgs.nixfmt-tree;

      devShells.default = pkgs.mkShell { packages = [ config.formatter ]; };
    };
}
