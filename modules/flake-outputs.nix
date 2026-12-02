{
  perSystem =
    { config, pkgs, ... }:
    {
      packages.figaro-apply = pkgs.callPackage ../tools/figaro-apply { };
      packages.figaro-queue-watch = pkgs.callPackage ../tools/figaro-queue-watch { };

      formatter = pkgs.nixfmt-tree;

      devShells.default = pkgs.mkShell { packages = [ config.formatter ]; };
    };
}
