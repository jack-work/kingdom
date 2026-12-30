{ inputs, config, ... }:
{
  perSystem =
    { pkgs, self', ... }:
    let
      inherit (pkgs) lib;

      home =
        modules:
        inputs.home-manager.lib.homeManagerConfiguration {
          inherit pkgs;
          modules = [
            config.flake.modules.homeManager.kingdom
            {
              home.username = "operator";
              home.homeDirectory = "/home/operator";
              home.stateVersion = "26.05";
            }
          ]
          ++ modules;
        };

      sampleModule = {
        my.kingdom.mode = "apply";
        my.roles = {
          standing.patrol = "Walk the walls.";
          orchestration = "Start from the lane index.";
          roles.crown = {
            form = "@aaaaaaaa";
            title = "Crown";
            seat = "king";
          };
          roles.planner = {
            title = "Planner";
            seat = "strategist";
            regiment = "backend";
            reportsTo = "lead";
          };
          roles.lead = {
            form = "@0123456789abcdef0123456789abcdef";
            title = "Lead";
            seat = "knight";
            regiment = "backend";
            reportsTo = "crown";
            charter = "Holds the order.";
            outfits = [ "fast" ];
            lanes.gate = "fleet.lane.lead.gate";
            standing.patrol = "Hold the gate.";
            fanout = {
              min_children = 1;
              max_children = 2;
              quota = 4;
            };
          };
          roles.clerk = {
            form = "@89abcdef";
            title = "Clerk";
            seat = "lead";
            regiment = "figaro";
            index = "fleet.clerk";
          };
          roles.inspector = {
            form = "@fedcba98";
            title = "Inspector";
            seat = "inspector";
            reviewers.max_children = 1;
          };
        };
      };

      sampleHm = (home [ sampleModule ]).config;

      failoverHm =
        (home [
          sampleModule
          {
            my.kingdom.seatFailover = {
              enable = true;
              routes = [
                "one"
                "two"
              ];
              secondReaders = [
                "bridge"
                "lead"
              ];
              extraSeats = [
                {
                  name = "Answerer";
                  form = "@12121212";
                }
              ];
            };
            my.roles.roles = {
              bridge = {
                form = "@e0e0e0e0";
                title = "Bridge";
                seat = "edge";
              };
              sapper = {
                form = "@5a5a5a5a";
                title = "Sapper";
                seat = "executor";
                regiment = "backend";
              };
            };
            my.roles.handoffTargets = {
              bridge-switch = {
                executor = "bridge";
                verifier = "lead";
              };
              bridge-repair = {
                executor = "bridge";
                verifier = "lead";
              };
              tunnel-switch = {
                executor = "sapper";
                verifier = "inspector";
              };
            };
          }
        ]).config;

      alarmHm =
        (home [
          sampleModule
          {
            my.kingdom.seatFailover = {
              enable = true;
              secondReaders = [ "lead" ];
              routes = [
                "one"
                "two"
              ];
              alarm = {
                enable = true;
                route = "keeper";
              };
            };
          }
        ]).config;

      rosterHm =
        (home [
          config.flake.modules.homeManager.roster
          { my.kingdom.mode = "apply"; }
        ]).config;
    in
    {
      checks = {
        figaro-apply = self'.packages.figaro-apply;
        figaro-seat-failover = self'.packages.figaro-seat-failover;
        figaro-failover-alarm = self'.packages.figaro-failover-alarm;

        seat-failover-reads-the-seats-the-kingdom-writes =
          let
            execOf = hm: lib.head hm.systemd.user.services.figaro-seat-failover.Service.ExecStart;
            exec = execOf failoverHm;
            alarmWith =
              alarm:
              let
                hm =
                  (home [
                    sampleModule
                    {
                      my.kingdom.seatFailover = {
                        enable = true;
                        routes = [ "one" ];
                        alarm = alarm // {
                          enable = true;
                        };
                      };
                    }
                  ]).config;
              in
              builtins.tryEval (
                builtins.deepSeq [
                  hm.systemd.user.services.figaro-failover-alarm.Service.ExecStart
                  (map (p: p.outPath) hm.home.packages)
                ] true
              );
            readBy =
              name:
              builtins.tryEval (
                execOf
                  (home [
                    sampleModule
                    {
                      my.kingdom.seatFailover = {
                        enable = true;
                        routes = [ "one" ];
                        secondReaders = [ name ];
                      };
                    }
                  ]).config
              );
            seats = lib.head (builtins.match ".* --seats ([^ ]+) .*" exec);
          in
          assert
            (alarmWith {
              route = "keeper";
            }).success;
          assert !(alarmWith { }).success;
          assert
            !(builtins.tryEval (
              execOf
                (home [
                  sampleModule
                  { my.kingdom.seatFailover.enable = true; }
                ]).config
            )).success;
          assert (readBy "lead").success;
          assert !(readBy "crown").success;
          assert !(readBy "nobody").success;
          pkgs.runCommand "seat-failover-reads-the-seats-the-kingdom-writes"
            {
              nativeBuildInputs = [
                pkgs.jq
                (pkgs.writeShellScriptBin "figaro" "echo 'error: no daemon here' >&2; exit 1")
              ];
            }
            ''
              jq -e '.king == "@aaaaaaaa" and .routes == ["one", "two"] and .second_readers == ["@e0e0e0e0", "@0123456789abcdef0123456789abcdef"]' ${seats}
              test "$(jq -r '[.seats[].name] | join(" ")' ${seats})" = "Crown Sapper Bridge Clerk Inspector Lead Answerer"
              jq -e 'has("alarm_state") | not' ${seats}
              alarm_seats=$(sed -E 's/.* --seats ([^ ]+) .*/\1/' <<< '${execOf alarmHm}')
              wake=${lib.getExe (lib.findFirst (p: lib.getName p == "wake-king") null alarmHm.home.packages)}
              grep -q -- '/bin/figaro-wake-king --king @aaaaaaaa --routes one,two --tell=@0123456789abcdef0123456789abcdef "$@"' $wake
              rc=0; FIGARO_ARIA=x $wake > said || rc=$?
              test $rc = 2
              grep -q "for a person" said
              jq -e '.alarm_state == "/home/operator/.local/state/figaro-failover-alarm/alarm.json"' "$alarm_seats"
              jq -e '[.seats[] | select(.quiet)] == [{name: "Sapper", form: "@5a5a5a5a", quiet: true, tell: ["@e0e0e0e0"]}, {name: "Bridge", form: "@e0e0e0e0", quiet: true, tell: ["@0123456789abcdef0123456789abcdef"]}]' ${seats}
              rc=0
              ${builtins.replaceStrings [ "/home/operator/.local/state" ] [ "$TMPDIR" ] exec} 2> err || rc=$?
              cat err
              test $rc = 1
              grep -q "figaro list: error: no daemon here" err
              touch $out
            '';

        a-test-names-nobody-who-lives =
          let
            forms = lib.attrValues rosterHm.my.roles.roles;
            ids = lib.unique (map (f: lib.removePrefix "@" f.form) (lib.filter (f: f.form != null) forms));
            living = pkgs.writeText "living" (
              lib.concatLines (lib.unique (ids ++ map (lib.substring 0 8) ids))
            );
          in
          assert lib.length ids > 10;
          pkgs.runCommand "a-test-names-nobody-who-lives" { } ''
            named() {
              find "$1" \( -name '*_test.go' -o -path '*/testdata/*' \) -type f -print0 > files
              test -s files || { echo "no test found in $1"; exit 1; }
              xargs -0 grep -nHwFf ${living} < files
            }
            mkdir -p made/testdata
            echo '{"king": "@${lib.head ids}"}' > made/testdata/x.json
            named made
            echo '{"king": "@90000001"}' > made/testdata/x.json
            if named made; then exit 1; fi
            if named ${../tools}; then exit 1; fi
            touch $out
          '';

        roster-renders =
          let
            rendered = rosterHm;
            faults = map (a: a.message) (builtins.filter (a: !a.assertion) rendered.assertions);
            manifest = builtins.fromJSON rendered.xdg.configFile."figaro/roles.json".text;
            files = lib.filterAttrs (
              n: _: n == "figaro/roles.json" || lib.hasPrefix "figaro/outfits/role-" n
            ) rendered.xdg.configFile;
            maxOrKic2 = [
              "opus5-max"
              "sonn5-max"
              "opus5-kic2"
              "sonn5-kic2"
            ];
            chain = [
              "opus5-auto"
              "sonn5-auto"
            ];
            lackingAuto = lib.attrNames (
              lib.filterAttrs (
                _: r:
                r.outfits != null
                && lib.any (o: lib.elem o r.outfits) maxOrKic2
                && !lib.all (o: lib.elem o r.outfits) chain
              ) rendered.my.roles.roles
            );
            fanoutOf = lib.mapAttrs (_: r: lib.filterAttrs (_: v: v != null) r.fanout) rendered.my.roles.roles;
            fullThrottle = [
              "backend-strategist"
              "backend-knight"
              "frontend-strategist"
              "frontend-knight"
              "figaro-strategist"
              "figaro-knight"
              "edge-engineer"
              "inspector"
            ];
            wantFanout = lib.genAttrs fullThrottle (_: {
              max_children = 40;
              quota = 40;
            });
            fanoutDrift = lib.attrNames (lib.filterAttrs (name: f: f != (wantFanout.${name} or { })) fanoutOf);
            lackingKic2 = lib.attrNames (
              lib.filterAttrs (
                _: r: r.outfits != null && lib.elem "opus5-kic" r.outfits && !lib.elem "sonn5-kic2" r.outfits
              ) rendered.my.roles.roles
            );
          in
          assert lib.assertMsg (faults == [ ]) (lib.concatStringsSep "\n" faults);
          assert lib.assertMsg (
            builtins.length manifest.roles == 12
          ) "the roster renders ${toString (builtins.length manifest.roles)} manifest rows, not 12";
          assert lib.assertMsg (
            lib.attrNames (lib.filterAttrs (_: r: r.seat == "executor") rendered.my.roles.roles) == [ ]
          ) "no seat of its own runs switches: the Edge Engineer starts them";
          assert lib.assertMsg (fanoutDrift == [ ])
            "the Strategists, Knights, Edge Engineer and Inspector keep max_children 40 and quota 40, and no other role's fan-out is managed; drift: ${toString fanoutDrift}";
          assert lib.assertMsg (lib.all (
            r:
            wantFanout ? ${r.name}
            == (lib.elem "system.fanout.max_children" r.managed && lib.elem "system.fanout.quota" r.managed)
          ) manifest.roles) "apply manages max_children and quota on exactly the eight full-throttle roles";
          assert lib.assertMsg (manifest.unminted == [ ]) "unminted: ${toString manifest.unminted}";
          assert lib.assertMsg (
            !lib.any (r: r.outfits != null && lib.elem "hk" r.outfits) (lib.attrValues rendered.my.roles.roles)
          ) "no role grants hk: Copilot retires claude-haiku-4.5 on 12-14";
          assert lib.assertMsg
            (lib.all (r: r.outfits != null && lib.elem "succession-standard" r.outfits) (
              lib.attrValues rendered.my.roles.roles
            ))
            "every role grants succession-standard, whatever model outfits it grants: ${
              toString (
                lib.attrNames (
                  lib.filterAttrs (
                    _: r: r.outfits == null || !lib.elem "succession-standard" r.outfits
                  ) rendered.my.roles.roles
                )
              )
            }";
          assert lib.assertMsg (lackingAuto == [ ])
            "every role that grants a Max or KIC-2 outfit grants opus5-auto and sonn5-auto, the rou2 chain outfits; lacking: ${toString lackingAuto}";
          assert lib.assertMsg (lackingKic2 == [ ])
            "every role that grants the KIC set grants sonn5-kic2, which every live role form carries; lacking: ${toString lackingKic2}";
          assert lib.assertMsg (lib.all
            (r: lib.elem "standing.work-orders" r.managed && lib.elem "chartered.studies" r.managed)
            manifest.roles
          ) "every role is told that work orders are August issues, and loses its study of a queue form";
          pkgs.linkFarm "roster-renders" (
            lib.mapAttrsToList (name: f: {
              inherit name;
              path = f.source;
            }) files
          );

        roles-json-readers =
          let
            homes = {
              sample = sampleHm.xdg.configFile;
              roster = rosterHm.xdg.configFile;
            };
            fakeFigaro = pkgs.writeShellScript "figaro" ''
              [ "$1 $2" = "form apply" ] || exit 1
              echo '{"outcome": "unchanged", "version": 1}'
            '';
          in
          pkgs.runCommand "roles-json-readers"
            {
              nativeBuildInputs = [ pkgs.jq ];
            }
            ''
              mkdir bin
              ln -s ${fakeFigaro} bin/figaro
              export PATH=$PWD/bin:$PATH HOME=$PWD
              ${lib.concatMapStrings (
                name:
                let
                  f = homes.${name};
                in
                ''
                  mkdir ${name}
                  jq '.figaro = ""' ${f."figaro/roles.json".source} > ${name}/roles.json
                  ${lib.getExe self'.packages.figaro-apply} --check -j --manifest ${name}/roles.json > ${name}/apply.jsonl
                  [ "$(jq -s length ${name}/apply.jsonl)" = "$(jq '.roles | length' ${name}/roles.json)" ]
                ''
              ) (lib.attrNames homes)}
              touch $out
            '';

        kingdom-roles =
          let
            files = sampleHm.xdg.configFile;
            refusedWith =
              decl:
              !(builtins.tryEval
                (home [
                  { my.kingdom.mode = "apply"; }
                  decl
                ]).activationPackage.drvPath
              ).success;
            refused = roles: refusedWith { my.roles.roles = roles; };
            one = extra: {
              a = {
                form = "@01234567";
                title = "A";
                seat = "lead";
                regiment = "figaro";
              }
              // extra;
            };
            regiment = {
              lead.title = "Lead";
              strategist = {
                title = "Strategist";
                fanout.max_children = 1;
              };
              knight = {
                title = "Knight";
                fanout.max_children = 1;
              };
            };
            templated =
              (home [
                {
                  my.kingdom.mode = "apply";
                  my.charter = {
                    centralCommand = {
                      form = "@aaaaaaaa";
                      title = "Crown";
                    };
                    regiments.north = regiment // {
                      knight = regiment.knight // {
                        form = "@bbbbbbbb";
                      };
                      executor = {
                        form = "@ffffffff";
                        title = "Executor";
                        fanout.max_children = 0;
                      };
                    };
                    regiments.south = regiment;
                    inspector = {
                      seat.title = "Inspector";
                      reviewers.max_children = 1;
                    };
                    edge = {
                      seat = {
                        form = "@eeeeeeee";
                        title = "Edge";
                        fanout.max_children = 1;
                      };
                    };
                  };
                }
              ]).config;
          in
          assert files ? "figaro/roles.json";
          assert builtins.any (p: lib.getName p == "figaro-apply") sampleHm.home.packages;
          assert !(sampleHm.systemd.user.services ? figaro-seat-failover);
          assert !(sampleHm.systemd.user.timers ? figaro-seat-failover);
          assert !(builtins.any (p: lib.getName p == "figaro-seat-failover") sampleHm.home.packages);
          assert builtins.any (p: lib.getName p == "figaro-seat-failover") failoverHm.home.packages;
          assert failoverHm.systemd.user.timers.figaro-seat-failover.Timer.OnUnitActiveSec == "2min";
          assert failoverHm.systemd.user.timers.figaro-seat-failover.Install.WantedBy == [ "timers.target" ];
          assert
            removeAttrs failoverHm.systemd.user.services.figaro-seat-failover.Service [ "ExecStart" ] == {
              Type = "oneshot";
              Environment = [
                "PATH=${failoverHm.home.profileDirectory}/bin"
                "FIGARO_NO_SELF_SPAWN=1"
              ];
              TimeoutStartSec = "5min";
              UMask = "0077";
              ProtectSystem = "strict";
              ProtectHome = "read-only";
              StateDirectory = "figaro-seat-failover";
              NoNewPrivileges = true;
              PrivateTmp = true;
              PrivateDevices = true;
              TemporaryFileSystem = "/dev/shm";
              PrivateNetwork = true;
              LockPersonality = true;
              RestrictSUIDSGID = true;
              RestrictAddressFamilies = "AF_UNIX";
              SystemCallArchitectures = "native";
            };
          assert
            !lib.hasInfix "--act" (
              lib.head failoverHm.systemd.user.services.figaro-seat-failover.Service.ExecStart
            );
          assert lib.hasInfix " run --act --seats " (
            lib.head
              (home [
                sampleModule
                {
                  my.kingdom.seatFailover = {
                    enable = true;
                    act = true;
                    routes = [ "one" ];
                  };
                }
              ]).config.systemd.user.services.figaro-seat-failover.Service.ExecStart
          );
          assert !(failoverHm.systemd.user.services ? figaro-failover-alarm);
          assert !(failoverHm.systemd.user.timers ? figaro-failover-alarm);
          assert !(builtins.any (p: lib.getName p == "figaro-failover-alarm") failoverHm.home.packages);
          assert builtins.any (p: lib.getName p == "figaro-failover-alarm") alarmHm.home.packages;
          assert builtins.any (p: lib.getName p == "wake-king") alarmHm.home.packages;
          assert !(builtins.any (p: lib.getName p == "wake-king") failoverHm.home.packages);
          assert alarmHm.systemd.user.timers.figaro-failover-alarm.Timer.OnUnitActiveSec == "5min";
          assert
            alarmHm.systemd.user.services.figaro-failover-alarm.Unit.Wants == [
              "figaro-failover-alarm-agent.service"
            ];
          assert
            alarmHm.systemd.user.services.figaro-failover-alarm.Unit.After == [
              "figaro-failover-alarm-agent.service"
            ];
          assert alarmHm.systemd.user.services.figaro-failover-alarm-agent.Service.KillMode == "process";
          assert !(failoverHm.systemd.user.services ? figaro-failover-alarm-agent);
          assert alarmHm.systemd.user.timers.figaro-failover-alarm.Install.WantedBy == [ "timers.target" ];
          assert lib.hasSuffix
            " run --king @aaaaaaaa --failover-state /home/operator/.local/state/figaro-seat-failover --state /home/operator/.local/state/figaro-failover-alarm --spare %t/figaro-failover-alarm --route keeper --hush %h/go/bin/hush"
            (lib.head alarmHm.systemd.user.services.figaro-failover-alarm.Service.ExecStart);
          assert
            removeAttrs alarmHm.systemd.user.services.figaro-failover-alarm.Service [
              "ExecStart"
              "StateDirectory"
              "Environment"
              "TimeoutStartSec"
              "RestrictAddressFamilies"
              "RuntimeDirectory"
              "RuntimeDirectoryPreserve"
            ] == removeAttrs failoverHm.systemd.user.services.figaro-seat-failover.Service [
              "ExecStart"
              "StateDirectory"
              "Environment"
              "TimeoutStartSec"
              "RestrictAddressFamilies"
              "PrivateNetwork"
            ];
          assert refused (one {
            form = "@xyz";
          });
          assert refused (
            one { lanes.b = "fleet.lane.a.b"; }
            // {
              b = {
                form = "@11234567";
                title = "B";
                seat = "lead";
                regiment = "figaro";
              };
            }
          );
          assert refused (one {
            lanes.c = "fleet.lane.b.d";
          });
          assert
            !(refused (one {
              lanes.c = "fleet.lane.b.c";
            }));
          assert refused (one {
            seat = "lead";
            fanout.max_children = 1;
          });
          assert refused (one {
            reviewers.max_children = 1;
          });
          assert refused (one {
            seat = "knight";
            regiment = null;
          });
          assert refused (one {
            reportsTo = "nobody";
          });
          assert refused (one {
            seat = "executor";
            regiment = null;
          });
          assert
            !(refused (one {
              seat = "executor";
              fanout.max_children = 0;
            }));
          assert refused (one {
            seat = "edge";
            fanout = {
              min_children = 3;
              max_children = 2;
            };
          });
          assert refused {
            reviewer-a = {
              form = "@01234567";
              title = "Reviewer";
              seat = "lead";
              regiment = "figaro";
            };
          };
          assert refused (
            one {
              seat = "king";
              regiment = null;
            }
            // {
              b = {
                form = "@11234567";
                title = "B";
                seat = "king";
              };
            }
          );
          pkgs.runCommand "kingdom-roles"
            {
              nativeBuildInputs = [ pkgs.python3 ];
              roleOutfits = builtins.toJSON (
                lib.mapAttrs (_: f: "${f.source}") (
                  lib.filterAttrs (n: _: lib.hasPrefix "figaro/outfits/role-" n) files
                )
              );
              templatedRoles = builtins.toJSON (
                lib.mapAttrs (_: r: {
                  inherit (r)
                    form
                    seat
                    regiment
                    reportsTo
                    ;
                  max = r.fanout.max_children;
                }) templated.my.roles.roles
              );
            }
            ''
              python3 - <<'PY'
              import json, os, tomllib
              m = json.load(open("${files."figaro/roles.json".source}"))
              roles = {r["name"]: r for r in m["roles"]}
              assert set(roles) == {"lead", "clerk", "inspector", "crown"}, roles
              assert m["unminted"] == ["planner"], m["unminted"]
              assert "queues" not in m, "work orders are August issues, found through each role's index"
              chartered = ["chartered." + k for k in ["regiment", "reports-to", "root", "seat", "studies", "succession-abdication", "succession-ttl"]]
              assert not any("seat" in r for r in m["roles"]), "roles.json carries no seat: figaro-apply reads it strictly"
              assert roles["lead"] == {"name": "lead", "form": "@0123456789abcdef0123456789abcdef", "outfits": ["role-lead"],
                  "managed": ["charter"] + chartered + ["lanes.gate", "name", "orchestration.policy", "role-name", "standing.patrol",
                  "system.fanout.max_children", "system.fanout.min_children", "system.fanout.quota", "system.grants.outfits"]}, roles["lead"]
              assert roles["clerk"]["managed"] == ["chartered.regiment", "chartered.root", "chartered.seat", "chartered.studies", "chartered.succession-abdication", "chartered.succession-ttl",
                  "index", "name", "orchestration.policy", "role-name", "standing.patrol"], roles["clerk"]
              assert not any(k == "queue" or k.startswith("queue.") for r in m["roles"] for k in r["managed"]), "the charter never manages queue entries"
              out = lambda n: tomllib.load(open(json.loads(os.environ["roleOutfits"])["figaro/outfits/role-" + n + ".toml"], "rb"))
              lead = out("lead")
              charter = lead.pop("charter")
              assert charter == "Holds the order.", charter
              assert lead.pop("chartered") == {"seat": "knight", "regiment": "backend", "root": "@aaaaaaaa", "reports-to": "@aaaaaaaa"}
              assert lead == {"name": "Lead", "role-name": "Lead", "lanes": {"gate": "fleet.lane.lead.gate"},
                  "standing": {"patrol": "Hold the gate."}, "orchestration": {"policy": "Start from the lane index."},
                  "system": {"grants": {"outfits": ["fast"]}, "fanout": {"min_children": 1, "max_children": 2, "quota": 4}}}, lead
              crown = out("crown")
              assert crown["chartered"] == {"seat": "king", "root": "@aaaaaaaa", "central-command": True}, crown
              for n, r in roles.items():
                  assert {"chartered.studies", "chartered.succession-abdication", "chartered.succession-ttl"} <= set(r["managed"]), (n, "a retired key stays managed so apply deletes it from live forms")
                  assert not any(k == "studies" or k.startswith("succession-") for k in out(n).get("chartered", {})), (n, "a retired key is never set")
              inspector = out("inspector")
              assert "charter" not in inspector, inspector
              assert inspector["chartered"]["reviewer-max-children"] == 1, inspector
              clerk = out("clerk")
              assert clerk["standing"] == {"patrol": "Walk the walls."} and "succession-policy" not in clerk, clerk
              for r in m["roles"]:
                  assert not any(k.startswith(("system.model", "system.provider", "succession-policy")) for k in r["managed"]), r
              rendered = json.loads(os.environ["roleOutfits"])
              assert not [n for n in rendered if n.endswith("-grants.toml")], ("the daemon holds holder grants; no role-*-grants outfit", rendered)
              for n, f in rendered.items():
                  assert "succession-policy" not in tomllib.load(open(f, "rb")), (n, "the daemon holds succession-policy")
              t = json.loads(os.environ["templatedRoles"])
              assert set(t) == {"central-command", "north-lead", "north-strategist", "north-knight", "north-executor", "south-lead", "south-strategist", "south-knight", "inspector", "edge-engineer"}, t
              assert t["central-command"]["seat"] == "king" and t["central-command"]["reportsTo"] is None, t
              for r in ("north", "south"):
                  assert t[r + "-lead"] == {"form": None, "seat": "lead", "regiment": r, "reportsTo": "central-command", "max": None}, t
                  assert t[r + "-strategist"]["reportsTo"] == r + "-lead" and t[r + "-strategist"]["max"] == 1, t
                  assert t[r + "-knight"]["reportsTo"] == r + "-lead" and t[r + "-knight"]["max"] == 1, t
              assert t["north-knight"]["form"] == "@bbbbbbbb", t
              assert t["north-executor"] == {"form": "@ffffffff", "seat": "executor", "regiment": "north", "reportsTo": "north-lead", "max": 0}, t
              assert t["inspector"]["reportsTo"] == "central-command" and t["inspector"]["max"] is None, t
              assert t["edge-engineer"] == {"form": "@eeeeeeee", "seat": "edge", "regiment": None, "reportsTo": "central-command", "max": 1}, t
              PY
              touch $out
            '';
      };
    };
}
