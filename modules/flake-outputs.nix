{
  perSystem =
    { config, pkgs, ... }:
    {
      packages.figaro-apply = pkgs.callPackage ../tools/figaro-apply { };
      packages.figaro-queue-watch = pkgs.callPackage ../tools/figaro-queue-watch { };
      packages.figaro-receipt = pkgs.callPackage ../tools/figaro-receipt { };

      formatter = pkgs.nixfmt-tree;

      devShells.default = pkgs.mkShell { packages = [ config.formatter ]; };
    };
}
