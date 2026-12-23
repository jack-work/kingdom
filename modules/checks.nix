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
            crossRegiment = true;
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
          forms.handoff = {
            form = "@cccccccc";
            title = "Handoff";
            under = "lead";
            studiedBy = [ "lead" ];
            kinds = [
              "work"
              "handoff"
            ];
          };
          forms.reviews = {
            form = "@dddddddd";
            title = "Reviews";
            under = "inspector";
            studiedBy = [
              "inspector"
              "crown"
            ];
            kinds = [ "review" ];
            priority = true;
          };
          forms.later = {
            title = "Later";
            under = "crown";
            studiedBy = [ "crown" ];
            kinds = [ "deploy" ];
          };
          queueContract = "https://contract.example.invalid/work-orders";
        };
      };

      sampleHm = (home [ sampleModule ]).config;

      deliveryHm =
        (home [
          sampleModule
          { my.kingdom.clockDelivery.enable = true; }
        ]).config;

      failoverHm =
        (home [
          sampleModule
          {
            my.kingdom.seatFailover = {
              enable = true;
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
              alarm = {
                enable = true;
                route = "keeper";
                wakeRoutes = [
                  "one"
                  "two"
                ];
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
        figaro-queue-watch = self'.packages.figaro-queue-watch;
        figaro-receipt = self'.packages.figaro-receipt;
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
              wakeRoutes = [ "one" ];
            }).success;
          assert !(alarmWith { route = "keeper"; }).success;
          assert !(alarmWith { wakeRoutes = [ "one" ]; }).success;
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
              jq -e '.king == "@aaaaaaaa" and .outfit == "default-copilot" and .provider == "copilot" and .second_readers == ["@e0e0e0e0", "@0123456789abcdef0123456789abcdef"]' ${seats}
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
            forms = lib.concatMap lib.attrValues [
              rosterHm.my.roles.roles
              rosterHm.my.roles.forms
            ];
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

        clock-delivery-off-stops-the-timer =
          pkgs.runCommand "clock-delivery-off-stops-the-timer"
            {
              nativeBuildInputs = [
                pkgs.sd-switch
                (pkgs.writeShellScriptBin "systemctl" ''
                  unit() { printf '%s\nDescription=%s\nActiveState=active\nRefuseManualStart=no\nRefuseManualStop=no\n' "Id=$1" "$1"; }
                  case "$*" in
                  "--user is-system-running") echo running ;;
                  "--user show * --state active,activating")
                    unit timers.target
                    for u in $ACTIVE; do echo; unit "$u"; done
                    ;;
                  *) echo "sd-switch ran systemctl $*" >&2; exit 1 ;;
                  esac
                '')
              ];
              off = sampleHm.home-files;
              on = deliveryHm.home-files;
            }
            ''
              units=.config/systemd/user
              test -z "$(find -L $off -name '*figaro-clock-deliver*')"
              test "$(cd $on/$units && find . -name '*figaro-clock-deliver*' | sort | xargs)" = "./figaro-clock-deliver.service ./figaro-clock-deliver.timer ./timers.target.wants/figaro-clock-deliver.timer"

              plan() { sd-switch --user --force-systemctl --dry-run --verbose --old-units "$1/$units" --new-units "$2/$units" | grep '^  ' | grep figaro-clock-deliver; }
              clock="figaro-queue-watch.timer figaro-clock-watch.timer"

              ACTIVE="$clock" plan $off $on | tee started
              test "$(cut -d'(' -f1 started | xargs)" = "Start figaro-clock-deliver.timer"

              export ACTIVE="$clock figaro-clock-deliver.timer figaro-clock-deliver.service"
              plan $on $off | tee stopped
              test "$(cut -d'(' -f1 stopped | xargs)" = "Stop figaro-clock-deliver.service Stop figaro-clock-deliver.timer"
              touch $out
            '';

        roster-renders =
          let
            rendered = rosterHm;
            faults = map (a: a.message) (builtins.filter (a: !a.assertion) rendered.assertions);
            manifest = builtins.fromJSON rendered.xdg.configFile."figaro/roles.json".text;
            files = lib.filterAttrs (
              n: _:
              n == "figaro/roles.json" || n == "figaro/role-seats.json" || lib.hasPrefix "figaro/outfits/role-" n
            ) rendered.xdg.configFile;
            seats = builtins.fromJSON rendered.xdg.configFile."figaro/role-seats.json".text;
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
          assert lib.assertMsg
            (
              seats.targets == {
                spain-switch = {
                  executor = "@460d7227d652f5af0603f96290376b01";
                  verifier = "@4f6f262b6205e70f7e27a38440872c40";
                };
                merlin-figaro-take = {
                  executor = "@563062e9582afc2589b4379f9ee8ad63";
                  verifier = "@4f6f262b6205e70f7e27a38440872c40";
                };
              }
            )
            "role-seats.json designates edge-engineer and backend-knight for a Spain switch, figaro-knight and backend-knight for a Merlin Figaro take";
          assert lib.assertMsg
            (lib.all (id: lib.elem id seats.cross_regiment) [
              "@a9243cc34e95162e82f0f51c06ef7eb4"
              "@96447061"
              "@460d7227d652f5af0603f96290376b01"
              "@4f6f262b6205e70f7e27a38440872c40"
              "@563062e9582afc2589b4379f9ee8ad63"
            ])
            "inspector, central-command, edge-engineer and every designated executor and verifier may take a hand-off across regiments";
          assert lib.assertMsg
            (
              seats.ordinary == {
                kinds = [
                  "work"
                  "fix"
                  "design"
                  "bug"
                  "integrate"
                ];
                queues = {
                  "@b209cbd770c316f06f4ca504fcad3d7b" = "backend";
                  "@3a187137300c27daac0e2f8c3a3cf0cd" = "frontend";
                  "@3f92d344e95b342ed9e42ced7b71e817" = "figaro";
                };
              }
            )
            "ordinary work is the five live kinds on each regiment's own handoff queue; the deploy and inspector queues are not ordinary";
          assert lib.assertMsg (
            builtins.length manifest.roles == 17
          ) "the roster renders ${toString (builtins.length manifest.roles)} manifest rows, not 17";
          assert lib.assertMsg (
            lib.attrNames (lib.filterAttrs (_: r: r.seat == "executor") rendered.my.roles.roles) == [ ]
          ) "no seat of its own runs switches: the Edge Engineer starts them";
          assert lib.assertMsg (fanoutDrift == [ ])
            "the Strategists, Knights, Edge Engineer and Inspector keep max_children 40 and quota 40, and no other role's fan-out is managed; drift: ${toString fanoutDrift}";
          assert lib.assertMsg (lib.all
            (
              r:
              wantFanout ? ${r.name}
              == (lib.elem "system.fanout.max_children" r.managed && lib.elem "system.fanout.quota" r.managed)
            )
            manifest.roles
          ) "apply manages max_children and quota on exactly the eight full-throttle roles";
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
          assert lib.assertMsg (
            map (q: q.name) manifest.queues == [
              "backend-handoff"
              "deploy"
              "figaro-handoff"
              "frontend-handoff"
              "inspector"
            ]
          ) "the roster watches queues ${toString (map (q: q.name) manifest.queues)}";
          assert lib.assertMsg (builtins.all (
            q: q.owner != null && q.studiers != [ ]
          ) manifest.queues) "a watched queue has no owner or no studier to tell";
          pkgs.linkFarm "roster-renders" (
            lib.mapAttrsToList (name: f: {
              inherit name;
              path = f.source;
            }) files
          );

        receipt-authority-rows-shared =
          assert lib.assertMsg (
            builtins.readFile ../tools/figaro-queue-watch/testdata/authority.json
            == builtins.readFile ../tools/figaro-receipt/testdata/authority.json
          ) "the producer and the watcher test one table of receipt authority rows";
          pkgs.runCommand "receipt-authority-rows-shared" { } "touch $out";

        owner-history-shared =
          assert lib.assertMsg (lib.all
            (
              f:
              builtins.readFile (../tools/figaro-queue-watch + "/${f}")
              == builtins.readFile (../tools/figaro-receipt + "/${f}")
            )
            [
              "ownerlog.go"
              "ownerlog_test.go"
              "testdata/ownerlog.json"
            ]
          ) "the producer and the watcher read an entry's first owner with one parser, tested on one table";
          pkgs.runCommand "owner-history-shared" { } "touch $out";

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
                  cp ${f."figaro/role-seats.json".source} ${name}/role-seats.json
                  ${lib.getExe self'.packages.figaro-apply} --check -j --manifest ${name}/roles.json > ${name}/apply.jsonl
                  [ "$(jq -s length ${name}/apply.jsonl)" = "$(jq '.roles | length' ${name}/roles.json)" ]
                  rc=0
                  ${lib.getExe self'.packages.figaro-queue-watch} --clock --manifest ${name}/roles.json --state ${name}/clock 2> ${name}/clock.err || rc=$?
                  [ "$rc" = 1 ]
                  jq -e '.sources["role-seats"] == "ok" and .sources.manifest == "ok"' ${name}/clock/status.json
                  rc=0
                  FIGARO_RECEIPT_ROLE=$(jq -r '.roles | keys[0]' ${name}/role-seats.json) FIGARO_ARIA=0123456789abcdef0123456789abcdef \
                    ${lib.getExe self'.packages.figaro-receipt} --seats ${name}/role-seats.json --figaro $PWD/bin/figaro \
                    --form @00000000 --entry probe-entry --stage claimed --event probe --due 2999-01-01T00:00:00Z 2> ${name}/receipt.err || rc=$?
                  [ "$rc" = 1 ] && ! grep -q "role seats" ${name}/receipt.err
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
            withForm = f: {
              my.roles.roles = one { };
              my.roles.forms.q = {
                title = "Q";
                under = "a";
                studiedBy = [ "a" ];
                kinds = [ "work" ];
              }
              // f;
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
                      handoff.form = "@cccccccc";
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
                      deploy.form = "@dddddddd";
                    };
                  };
                }
              ]).config;
          in
          assert files ? "figaro/roles.json";
          assert builtins.any (p: lib.getName p == "figaro-apply") sampleHm.home.packages;
          assert builtins.any (p: lib.getName p == "figaro-queue-watch") sampleHm.home.packages;
          assert
            sampleHm.systemd.user.services.figaro-queue-watch.Service.ExecStart == [
              "${lib.getExe self'.packages.figaro-queue-watch} --manifest /home/operator/.config/figaro/roles.json --state /home/operator/.local/state/figaro-queue-watch"
            ];
          assert sampleHm.systemd.user.timers.figaro-queue-watch.Timer.OnUnitActiveSec == "5min";
          assert sampleHm.systemd.user.timers.figaro-queue-watch.Install.WantedBy == [ "timers.target" ];
          assert !((home [ ]).config.systemd.user.timers ? figaro-queue-watch);
          assert !((home [ ]).config.systemd.user.services ? figaro-queue-watch);
          assert
            sampleHm.systemd.user.services.figaro-clock-watch.Service.ExecStart == [
              "${lib.getExe self'.packages.figaro-queue-watch} --clock --manifest /home/operator/.config/figaro/roles.json --state /home/operator/.local/state/figaro-clock-watch"
            ];
          assert sampleHm.systemd.user.services.figaro-clock-watch.Service.Type == "oneshot";
          assert lib.elem "FIGARO_NO_SELF_SPAWN=1"
            sampleHm.systemd.user.services.figaro-clock-watch.Service.Environment;
          assert
            lib.filterAttrs (
              n: _:
              lib.elem n [
                "UMask"
                "ProtectSystem"
                "ProtectHome"
                "StateDirectory"
                "ReadWritePaths"
                "NoNewPrivileges"
                "PrivateTmp"
                "PrivateDevices"
                "TemporaryFileSystem"
                "PrivateNetwork"
                "LockPersonality"
                "RestrictSUIDSGID"
                "RestrictAddressFamilies"
                "SystemCallArchitectures"
              ]
            ) sampleHm.systemd.user.services.figaro-clock-watch.Service == {
              UMask = "0077";
              ProtectSystem = "strict";
              ProtectHome = "read-only";
              StateDirectory = "figaro-clock-watch";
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
          assert sampleHm.systemd.user.timers.figaro-clock-watch.Timer.OnUnitActiveSec == "5min";
          assert sampleHm.systemd.user.timers.figaro-clock-watch.Install.WantedBy == [ "timers.target" ];
          assert
            !lib.hasInfix "figaro-queue-watch" (
              builtins.toJSON [
                sampleHm.systemd.user.services.figaro-clock-watch.Unit
                sampleHm.systemd.user.timers.figaro-clock-watch.Unit
                sampleHm.systemd.user.timers.figaro-clock-watch.Timer
                sampleHm.systemd.user.timers.figaro-clock-watch.Install
              ]
            );
          assert !(sampleHm.systemd.user.services ? figaro-seat-failover);
          assert !(sampleHm.systemd.user.timers ? figaro-seat-failover);
          assert !(builtins.any (p: lib.getName p == "figaro-seat-failover") sampleHm.home.packages);
          assert builtins.any (p: lib.getName p == "figaro-seat-failover") failoverHm.home.packages;
          assert lib.hasSuffix
            " --clock --manifest /home/operator/.config/figaro/roles.json --state /home/operator/.local/state/figaro-clock-watch --failover /home/operator/.local/state/figaro-seat-failover"
            (lib.head failoverHm.systemd.user.services.figaro-clock-watch.Service.ExecStart);
          assert failoverHm.systemd.user.timers.figaro-seat-failover.Timer.OnUnitActiveSec == "2min";
          assert failoverHm.systemd.user.timers.figaro-seat-failover.Install.WantedBy == [ "timers.target" ];
          assert
            removeAttrs failoverHm.systemd.user.services.figaro-seat-failover.Service [
              "ExecStart"
              "StateDirectory"
            ] == removeAttrs sampleHm.systemd.user.services.figaro-clock-watch.Service [
              "ExecStart"
              "StateDirectory"
            ];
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
            ] == removeAttrs sampleHm.systemd.user.services.figaro-clock-watch.Service [
              "ExecStart"
              "StateDirectory"
              "Environment"
              "TimeoutStartSec"
              "RestrictAddressFamilies"
              "PrivateNetwork"
            ];
          assert !((home [ ]).config.systemd.user.timers ? figaro-clock-watch);
          assert !((home [ ]).config.systemd.user.services ? figaro-clock-watch);
          assert !((home [ ]).config.systemd.user.timers ? figaro-clock-deliver);
          assert !((home [ ]).config.systemd.user.services ? figaro-clock-deliver);
          assert !(sampleHm.systemd.user.timers ? figaro-clock-deliver);
          assert !(sampleHm.systemd.user.services ? figaro-clock-deliver);
          assert deliveryHm.systemd.user.timers.figaro-clock-deliver.Install.WantedBy == [ "timers.target" ];
          assert
            deliveryHm.systemd.user.timers.figaro-clock-deliver.Timer == {
              OnActiveSec = "4min";
              OnUnitActiveSec = "5min";
            };
          assert
            deliveryHm.systemd.user.services.figaro-clock-watch.Service.ExecStart == [
              "${lib.getExe self'.packages.figaro-queue-watch} --clock --manifest /home/operator/.config/figaro/roles.json --state /home/operator/.local/state/figaro-clock-watch --delivery /home/operator/.local/state/figaro-clock-deliver"
            ];
          assert
            deliveryHm.systemd.user.services.figaro-clock-deliver.Service.ExecStart == [
              "${lib.getExe self'.packages.figaro-queue-watch} --deliver --clock-state /home/operator/.local/state/figaro-clock-watch --state /home/operator/.local/state/figaro-clock-deliver --token-command '%h/go/bin/hush oauth get figscope-drop'"
            ];
          assert
            removeAttrs deliveryHm.systemd.user.services.figaro-clock-deliver.Service [
              "ExecStart"
              "Environment"
            ] == {
              Type = "oneshot";
              TimeoutStartSec = "2min";
              UMask = "0077";
              ProtectSystem = "strict";
              ProtectHome = "tmpfs";
              StateDirectory = "figaro-clock-deliver";
              BindPaths = "/home/operator/.local/state/figaro-clock-deliver";
              BindReadOnlyPaths = [
                "-/home/operator/.local/state/figaro-clock-watch"
                "-${deliveryHm.home.profileDirectory}"
                "-/home/operator/.config/hush/hush.toml"
                "-%h/go/bin/hush"
                "-%t/hush/agent.sock"
              ];
              InaccessiblePaths = [
                "-/run/dbus"
                "-/run/tailscale"
                "-/nix/var/nix/daemon-socket"
              ];
              TemporaryFileSystem = "/dev/shm";
              PrivateTmp = true;
              PrivateDevices = true;
              NoNewPrivileges = true;
              LockPersonality = true;
              RestrictSUIDSGID = true;
              RestrictNamespaces = true;
              RestrictRealtime = true;
              RestrictAddressFamilies = "AF_UNIX AF_INET AF_INET6";
              SystemCallArchitectures = "native";
            };
          assert
            deliveryHm.systemd.user.services.figaro-clock-deliver.Service.Environment == [
              "PATH=${deliveryHm.home.profileDirectory}/bin"
              "DBUS_SESSION_BUS_ADDRESS=unix:path=/nonexistent"
            ];
          assert
            removeAttrs deliveryHm.systemd.user.services.figaro-clock-watch.Service [ "ExecStart" ]
            == removeAttrs sampleHm.systemd.user.services.figaro-clock-watch.Service [ "ExecStart" ];
          assert
            !lib.hasInfix "figaro-queue-watch" (
              builtins.toJSON [
                deliveryHm.systemd.user.services.figaro-clock-deliver.Unit
                deliveryHm.systemd.user.timers.figaro-clock-deliver
              ]
            );
          assert lib.all
            (
              command:
              !(builtins.tryEval
                (home [
                  sampleModule
                  {
                    my.kingdom.clockDelivery = {
                      enable = true;
                      tokenCommand = command;
                    };
                  }
                ]).activationPackage.drvPath
              ).success
            )
            [
              "hush oauth get 'x'"
              "hush oauth get x\nExecStartPost=/bin/true"
              "%h/go/bin/hush oauth get x\nExecStartPost=/bin/true"
              "hush oauth get x\rExecStartPost=/bin/true"
              "%h/go/bin/hush oauth get x\r"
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
          assert !(refusedWith (withForm { }));
          assert !(builtins.tryEval (home [ (withForm { }) ]).activationPackage.drvPath).success;
          assert refusedWith (withForm {
            kinds = [ ];
          });
          assert refusedWith (withForm {
            priority = true;
          });
          assert refusedWith (withForm {
            under = "nobody";
          });
          assert refusedWith (withForm {
            studiedBy = [ "nobody" ];
          });
          assert refusedWith (withForm {
            studiedBy = [ ];
          });
          assert refusedWith (
            lib.recursiveUpdate (withForm { kinds = [ "review" ]; }) {
              my.roles.forms.r = {
                title = "R";
                under = "a";
                studiedBy = [ "a" ];
                kinds = [ "review" ];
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
              templatedForms = builtins.toJSON (
                lib.mapAttrs (_: f: {
                  inherit (f)
                    form
                    under
                    studiedBy
                    kinds
                    priority
                    ;
                }) templated.my.roles.forms
              );
            }
            ''
              python3 - <<'PY'
              import json, os, tomllib
              m = json.load(open("${files."figaro/roles.json".source}"))
              roles = {r["name"]: r for r in m["roles"]}
              assert set(roles) == {"lead", "clerk", "inspector", "crown", "form-handoff", "form-reviews"}, roles
              assert m["unminted"] == ["planner", "form-later"], m["unminted"]
              assert m["queues"] == [
                  {"name": "handoff", "form": "@cccccccc", "owner": "@0123456789abcdef0123456789abcdef", "studiers": ["@0123456789abcdef0123456789abcdef"]},
                  {"name": "reviews", "form": "@dddddddd", "owner": "@fedcba98", "studiers": ["@fedcba98", "@aaaaaaaa"]}], m["queues"]
              chartered = ["chartered." + k for k in ["regiment", "reports-to", "root", "seat", "studies", "succession-abdication", "succession-ttl"]]
              assert not any("seat" in r for r in m["roles"]), "roles.json carries no seat: figaro-apply reads it strictly"
              assert json.load(open("${files."figaro/role-seats.json".source}")) == {"v": 1, "roles": {
                  "@0123456789abcdef0123456789abcdef": {"name": "lead", "seat": "knight", "regiment": "backend", "title": "Lead"},
                  "@89abcdef": {"name": "clerk", "seat": "lead", "regiment": "figaro", "title": "Clerk"},
                  "@fedcba98": {"name": "inspector", "seat": "inspector", "regiment": None, "title": "Inspector"},
                  "@aaaaaaaa": {"name": "crown", "seat": "king", "regiment": None, "title": "Crown"}},
                  "cross_regiment": ["@0123456789abcdef0123456789abcdef", "@aaaaaaaa", "@fedcba98"], "targets": {},
                  "ordinary": {"kinds": [], "queues": {}}}, "role-seats.json gives each minted role its seat, regiment, name and title; queue forms and unminted seats have none"
              assert roles["lead"] == {"name": "lead", "form": "@0123456789abcdef0123456789abcdef", "outfits": ["role-lead"],
                  "managed": ["charter"] + chartered + ["lanes.gate", "name", "orchestration.policy", "role-name", "standing.patrol",
                  "system.fanout.max_children", "system.fanout.min_children", "system.fanout.quota", "system.grants.outfits"]}, roles["lead"]
              assert roles["clerk"]["managed"] == ["chartered.regiment", "chartered.root", "chartered.seat", "chartered.succession-abdication", "chartered.succession-ttl",
                  "index", "name", "orchestration.policy", "role-name", "standing.patrol"], roles["clerk"]
              assert not any(k == "queue" or k.startswith("queue.") for r in m["roles"] for k in r["managed"]), "the charter never manages queue entries"
              assert not any(k.startswith("queue-contract") for n, r in roles.items() if not n.startswith("form-") for k in r["managed"]), "queues live on queue forms, not role forms"
              out = lambda n: tomllib.load(open(json.loads(os.environ["roleOutfits"])["figaro/outfits/role-" + n + ".toml"], "rb"))
              lead = out("lead")
              charter = lead.pop("charter")
              assert charter.startswith("Holds the order.\n\n## Work orders\n\n"), charter
              assert "conditional on the version it read" in charter and "handcrafted codename" in charter and "priority map" not in charter, charter
              assert lead.pop("chartered") == {"seat": "knight", "regiment": "backend", "root": "@aaaaaaaa", "reports-to": "@aaaaaaaa",
                  "studies": ["@cccccccc"]}
              assert lead == {"name": "Lead", "role-name": "Lead", "lanes": {"gate": "fleet.lane.lead.gate"},
                  "standing": {"patrol": "Hold the gate."}, "orchestration": {"policy": "Start from the lane index."},
                  "system": {"grants": {"outfits": ["fast"]}, "fanout": {"min_children": 1, "max_children": 2, "quota": 4}}}, lead
              crown = out("crown")
              assert crown["chartered"] == {"seat": "king", "root": "@aaaaaaaa", "central-command": True, "studies": ["@dddddddd"]}, crown
              for n, r in roles.items():
                  if n.startswith("form-"):
                      continue
                  assert {"chartered.succession-abdication", "chartered.succession-ttl"} <= set(r["managed"]), (n, "a retired key stays managed so apply deletes it from live forms")
                  assert not any(k.startswith("succession-") for k in out(n).get("chartered", {})), (n, "a retired key is never set")
              assert "priority map" in crown["charter"], crown["charter"]
              inspector = out("inspector")
              assert inspector["charter"].startswith("## Work orders\n\n") and "minted here at runtime" in inspector["charter"], inspector["charter"]
              assert inspector["chartered"]["reviewer-max-children"] == 1 and "queue-contract" not in inspector, inspector
              handoff = out("form-handoff")
              assert handoff == {"name": "Handoff", "chartered": {"kind": "queue-form", "root": "@aaaaaaaa", "under": "@0123456789abcdef0123456789abcdef"},
                  "queue-contract": {"version": "v0", "contract": "https://contract.example.invalid/work-orders", "kinds": ["work", "handoff"], "priority": False,
                  "entries": "queue.<id>", "id": "two hyphenated lowercase words, unique on the form", "order": "priority, then state_at", "posters-write": "queue.**",
                  "states": ["posted", "claimed", "blocked", "review", "done", "cancelled"]}}, handoff
              reviews = out("form-reviews")
              assert reviews["queue-contract"]["priority"] is True and reviews["queue-contract"]["kinds"] == ["review"] and reviews["chartered"]["under"] == "@fedcba98", reviews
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
              f = json.loads(os.environ["templatedForms"])
              assert set(f) == {"north-handoff", "south-handoff", "inspector", "deploy"}, f
              assert f["north-handoff"] == {"form": "@cccccccc", "under": "north-lead", "studiedBy": ["north-knight"], "kinds": ["work", "handoff"], "priority": False}, f
              assert f["inspector"]["studiedBy"] == ["inspector", "central-command"] and f["inspector"]["priority"] is True, f
              assert f["deploy"] == {"form": "@dddddddd", "under": "edge-engineer", "studiedBy": ["edge-engineer"], "kinds": ["deploy"], "priority": False}, f
              PY
              touch $out
            '';
      };
    };
}
