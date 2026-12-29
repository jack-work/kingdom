{ ... }:
{
  flake.modules.homeManager.kingdom =
    hm@{ lib, ... }:
    let
      cfg = hm.config.my.charter;

      seat =
        extra:
        lib.types.submodule {
          options = {
            form = lib.mkOption {
              type = lib.types.nullOr lib.types.str;
              default = null;
            };
            title = lib.mkOption { type = lib.types.str; };
            charter = lib.mkOption {
              type = lib.types.nullOr (lib.types.either lib.types.str lib.types.path);
              default = null;
            };
            outfits = lib.mkOption {
              type = lib.types.nullOr (lib.types.listOf lib.types.str);
              default = null;
            };
            lanes = lib.mkOption {
              type = lib.types.attrsOf lib.types.str;
              default = { };
            };
            index = lib.mkOption {
              type = lib.types.nullOr lib.types.str;
              default = null;
            };
            standing = lib.mkOption {
              type = lib.types.attrsOf lib.types.str;
              default = { };
            };
          }
          // extra;
        };

      limits = {
        fanout = {
          min_children = lib.mkOption {
            type = lib.types.nullOr lib.types.ints.unsigned;
            default = null;
          };
          max_children = lib.mkOption {
            type = lib.types.nullOr lib.types.ints.unsigned;
            default = null;
          };
          quota = lib.mkOption {
            type = lib.types.nullOr lib.types.ints.unsigned;
            default = null;
          };
        };
      };

      floor = {
        fanout.min_children = lib.mkOption {
          type = lib.types.nullOr lib.types.ints.unsigned;
          default = null;
        };
      };

      roleOf =
        s: extra:
        {
          inherit (s)
            form
            title
            charter
            outfits
            lanes
            index
            standing
            ;
        }
        // extra;

      kingName = "central-command";

      regimentRoles = lib.concatMapAttrs (
        name: r:
        {
          "${name}-lead" = roleOf r.lead {
            seat = "lead";
            regiment = name;
            reportsTo = kingName;
            fanout.min_children = r.lead.fanout.min_children;
          };
          "${name}-strategist" = roleOf r.strategist {
            seat = "strategist";
            regiment = name;
            reportsTo = "${name}-lead";
            inherit (r.strategist) fanout;
          };
          "${name}-knight" = roleOf r.knight {
            seat = "knight";
            regiment = name;
            reportsTo = "${name}-lead";
            inherit (r.knight) fanout;
          };
        }
        // lib.optionalAttrs (r.executor != null) {
          "${name}-executor" = roleOf r.executor {
            seat = "executor";
            regiment = name;
            reportsTo = "${name}-lead";
            inherit (r.executor) fanout;
          };
        }
      ) cfg.regiments;

    in
    {
      options.my.charter = {
        centralCommand = lib.mkOption {
          type = lib.types.nullOr (seat floor);
          default = null;
          description = "The King's seat, the root of central command: every regiment lead, the Inspector and the Edge Engineer are drawn under it.";
        };
        regiments = lib.mkOption {
          default = { };
          description = "Persistent regiments, each the same shape: a lead with a Strategist and a Knight drawn under it and an optional executor beside them.";
          type = lib.types.attrsOf (
            lib.types.submodule (
              { name, ... }:
              {
                options = {
                  lead = lib.mkOption { type = seat floor; };
                  strategist = lib.mkOption { type = seat limits; };
                  knight = lib.mkOption { type = seat limits; };
                  executor = lib.mkOption {
                    type = lib.types.nullOr (seat limits);
                    default = null;
                  };
                };
              }
            )
          );
        };
        inspector = lib.mkOption {
          default = null;
          description = "The Inspector: leases reviewers under itself on demand.";
          type = lib.types.nullOr (
            lib.types.submodule {
              options = {
                seat = lib.mkOption { type = seat limits; };
                reviewers.max_children = lib.mkOption {
                  type = lib.types.nullOr lib.types.ints.unsigned;
                  default = null;
                };
              };
            }
          );
        };
        edge = lib.mkOption {
          default = null;
          description = "The Edge Engineer: starts every regiment's switches, and fans out edge forks.";
          type = lib.types.nullOr (
            lib.types.submodule {
              options = {
                seat = lib.mkOption { type = seat limits; };
              };
            }
          );
        };
      };

      config = lib.mkIf (cfg.centralCommand != null) {
        my.roles.roles = {
          ${kingName} = roleOf cfg.centralCommand {
            seat = "king";
            fanout.min_children = cfg.centralCommand.fanout.min_children;
          };
        }
        // regimentRoles
        // lib.optionalAttrs (cfg.inspector != null) {
          inspector = roleOf cfg.inspector.seat {
            seat = "inspector";
            reportsTo = kingName;
            inherit (cfg.inspector.seat) fanout;
            inherit (cfg.inspector) reviewers;
          };
        }
        // lib.optionalAttrs (cfg.edge != null) {
          edge-engineer = roleOf cfg.edge.seat {
            seat = "edge";
            reportsTo = kingName;
            inherit (cfg.edge.seat) fanout;
          };
        };
      };
    };
}
