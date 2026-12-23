{
  perSystem =
    { config, pkgs, ... }:
    {
      packages.figaro-apply = pkgs.callPackage ../tools/figaro-apply { };
      packages.figaro-queue-watch = pkgs.callPackage ../tools/figaro-queue-watch { };
      packages.figaro-seat-failover = pkgs.callPackage ../tools/figaro-seat-failover { };
      packages.figaro-failover-alarm = pkgs.callPackage ../tools/figaro-failover-alarm { };
      packages.figaro-receipt = pkgs.callPackage ../tools/figaro-receipt { };

      formatter = pkgs.nixfmt-tree;

      devShells.default = pkgs.mkShell { packages = [ config.formatter ]; };
    };
}
