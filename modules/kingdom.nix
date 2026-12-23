{ ... }:
{
  flake.modules.homeManager.kingdom =
    hm@{ pkgs, lib, ... }:
    let
      cfg = hm.config.my.roles;
      applies = hm.config.my.kingdom.mode == "apply";
      delivery = hm.config.my.kingdom.clockDelivery;
      failover = hm.config.my.kingdom.seatFailover;
      figaroPkg = hm.config.my.figaro.package or null;
      toml = pkgs.formats.toml { };
      text = d: if builtins.isPath d then lib.removeSuffix "\n" (builtins.readFile d) else d;

      formsOf = name: lib.filterAttrs (_: f: lib.elem name f.studiedBy) cfg.forms;
      formIds = fs: builtins.filter (v: v != null) (lib.mapAttrsToList (_: f: f.form) fs);
      minted = lib.filterAttrs (_: r: r.form != null) cfg.roles;
      mintedForms = lib.filterAttrs (_: f: f.form != null) cfg.forms;
      limited = [
        "strategist"
        "knight"
        "edge"
        "executor"
        "inspector"
      ];
      ofSeat = seat: lib.attrNames (lib.filterAttrs (_: r: r.seat == seat) cfg.roles);
      rootForm =
        let
          kings = ofSeat "king";
        in
        if kings == [ ] then null else cfg.roles.${builtins.head kings}.form;
      takes = kind: lib.attrNames (lib.filterAttrs (_: f: lib.elem kind f.kinds) cfg.forms);

      faults =
        lib.concatLists (
          lib.mapAttrsToList (
            name: r:
            lib.optional (
              r.form != null && builtins.match "@([0-9a-f]{8}|[0-9a-f]{32})" r.form == null
            ) "${name}: form '${r.form}' must be @ and 8 or 32 hex digits"
            ++ map (l: "${name}: lane ${l} is a role; a lane is never a role") (
              builtins.filter (l: cfg.roles ? ${l}) (builtins.attrNames r.lanes)
            )
            ++ map (l: "${name}: lane ${l}: '${r.lanes.${l}}' is not fleet.lane.<lead>.${l}") (
              builtins.filter (l: builtins.match "fleet\\.lane\\.[a-z0-9-]+\\.${l}" r.lanes.${l} == null) (
                builtins.attrNames r.lanes
              )
            )
            ++ lib.optional (
              r.fanout.min_children != null
              && r.fanout.max_children != null
              && r.fanout.min_children > r.fanout.max_children
            ) "${name}: fanout.min_children is above max_children"
            ++ lib.optional (lib.hasPrefix "reviewer" name) "${name}: reviewer roles are minted at runtime by the Inspector, never declared"
            ++
              lib.optional ((r.fanout.max_children != null || r.fanout.quota != null) && !lib.elem r.seat limited)
                "${name}: fan-out limits sit only on Knights, Strategists, executors, the Inspector, reviewers and the Edge Engineer, not on a ${r.seat} seat"
            ++ lib.optional (
              r.reviewers.max_children != null && r.seat != "inspector"
            ) "${name}: only the Inspector sets the fan-out of the reviewers it mints"
            ++ lib.optional (
              lib.elem r.seat [
                "strategist"
                "knight"
                "lead"
                "executor"
              ]
              && r.regiment == null
            ) "${name}: a ${r.seat} belongs to a regiment"
            ++ lib.optional (
              r.reportsTo != null && !(cfg.roles ? ${r.reportsTo})
            ) "${name}: reports to ${r.reportsTo}, which the charter does not declare"
          ) cfg.roles
        )
        ++
          lib.concatMap
            (
              seat:
              lib.optional (
                builtins.length (ofSeat seat) > 1
              ) "one ${seat} seat only; declared by ${lib.concatStringsSep ", " (ofSeat seat)}"
            )
            [
              "king"
              "inspector"
              "edge"
            ]
        ++ lib.concatLists (
          lib.mapAttrsToList (
            name: f:
            lib.optional (
              f.form != null && builtins.match "@([0-9a-f]{8}|[0-9a-f]{32})" f.form == null
            ) "form ${name}: '${f.form}' must be @ and 8 or 32 hex digits"
            ++ lib.optional (f.kinds == [ ]) "form ${name}: a queue takes at least one kind"
            ++ lib.optional (
              f.priority && !lib.elem "review" f.kinds
            ) "form ${name}: only the review queue is a priority map"
            ++ lib.optional (
              !(cfg.roles ? ${f.under})
            ) "form ${name}: drawn under ${f.under}, which the charter does not declare"
            ++ map (r: "form ${name}: studied by ${r}, which the charter does not declare") (
              builtins.filter (r: !(cfg.roles ? ${r})) f.studiedBy
            )
            ++ lib.optional (f.studiedBy == [ ]) "form ${name}: nobody studies it, so nobody claims from it"
          ) cfg.forms
        )
        ++
          lib.optional (builtins.length (takes "review") > 1)
            "review requests have one home, the Inspector; taken by ${lib.concatStringsSep ", " (takes "review")}";

      claimSection =
        priority:
        "## Work orders\n\n"
        + text cfg.claimRules
        + lib.optionalString priority ("\n\n" + text cfg.reviewRules);

      charterOf =
        name: r:
        let
          own = if r.charter == null then null else text r.charter;
          studied = formsOf name;
        in
        if studied == { } then
          own
        else
          lib.concatStringsSep "\n\n" (
            lib.optional (own != null) own
            ++ [ (claimSection (lib.any (f: f.priority) (lib.attrValues studied))) ]
          );

      contractOf =
        f:
        lib.filterAttrs (_: v: v != null) {
          version = "v0";
          contract = cfg.queueContract;
          inherit (f) kinds priority;
          entries = "queue.<id>";
          id = "two hyphenated lowercase words, unique on the form";
          order = "priority, then state_at";
          posters-write = "queue.**";
          states = [
            "posted"
            "claimed"
            "blocked"
            "review"
            "done"
            "cancelled"
          ];
        };

      formKeysOf = f: {
        name = f.title;
        queue-contract = contractOf f;
        chartered = lib.filterAttrs (_: v: v != null) {
          kind = "queue-form";
          root = rootForm;
          under = cfg.roles.${f.under}.form or null;
        };
      };

      keysOf =
        name: r:
        lib.filterAttrs (_: v: v != null) {
          charter = charterOf name r;
          name = r.title;
          role-name = r.title;
          lanes = if r.lanes == { } then null else r.lanes;
          inherit (r) index;
          standing = if cfg.standing // r.standing == { } then null else cfg.standing // r.standing;
          orchestration = if cfg.orchestration == null then null else { policy = cfg.orchestration; };
          chartered = lib.filterAttrs (_: v: v != null) {
            inherit (r) seat regiment;
            root = rootForm;
            central-command = if r.seat == "king" then true else null;
            reports-to = if r.reportsTo == null then null else cfg.roles.${r.reportsTo}.form;
            reviewer-max-children = r.reviewers.max_children;
            studies = if formIds (formsOf name) == [ ] then null else formIds (formsOf name);
          };
          system =
            let
              fanout = lib.filterAttrs (_: v: v != null) { inherit (r.fanout) min_children max_children quota; };
              sys =
                lib.optionalAttrs (r.outfits != null) { grants.outfits = r.outfits; }
                // lib.optionalAttrs (fanout != { }) { inherit fanout; };
            in
            if sys == { } then null else sys;
        };

      retiredKeys = [
        "chartered.succession-abdication"
        "chartered.succession-ttl"
      ];

      managedOf =
        keys:
        lib.concatMap (
          k:
          if builtins.isAttrs keys.${k} then
            map (sub: "${k}.${sub}") (
              if k == "system" then
                lib.concatLists (
                  lib.mapAttrsToList (g: v: map (leaf: "${g}.${leaf}") (builtins.attrNames v)) keys.system
                )
              else
                builtins.attrNames keys.${k}
            )
          else
            [ k ]
        ) (builtins.attrNames keys);

      manifest = {
        figaro = if figaroPkg == null then "" else lib.getExe' figaroPkg "figaro";
        roles =
          lib.mapAttrsToList (name: r: {
            inherit name;
            inherit (r) form;
            outfits = [ "role-${name}" ];
            managed = lib.sort lib.lessThan (managedOf (keysOf name r) ++ retiredKeys);
          }) minted
          ++ lib.mapAttrsToList (name: f: {
            name = "form-${name}";
            inherit (f) form;
            outfits = [ "role-form-${name}" ];
            managed = managedOf (formKeysOf f);
          }) mintedForms;
        unminted =
          lib.attrNames (lib.filterAttrs (_: r: r.form == null) cfg.roles)
          ++ map (n: "form-${n}") (lib.attrNames (lib.filterAttrs (_: f: f.form == null) cfg.forms));
        queues = lib.mapAttrsToList (name: f: {
          inherit name;
          inherit (f) form;
          owner = cfg.roles.${f.under}.form or null;
          studiers = builtins.filter (v: v != null) (map (r: cfg.roles.${r}.form or null) f.studiedBy);
        }) mintedForms;
      };

      targetForm =
        target: name:
        if minted ? ${name} then
          minted.${name}.form
        else
          throw "handoffTargets.${target} names ${name}, which is no minted role";
      targets = lib.mapAttrs (target: t: {
        executor = targetForm target t.executor;
        verifier = targetForm target t.verifier;
      }) cfg.handoffTargets;
      ordinaryQueues = lib.mapAttrs' (_: f: lib.nameValuePair f.form cfg.roles.${f.under}.regiment) (
        lib.filterAttrs (
          _: f:
          cfg.roles ? ${f.under}
          && cfg.roles.${f.under}.seat == "lead"
          && cfg.roles.${f.under}.regiment != null
          && lib.elem "work" f.kinds
        ) mintedForms
      );
      roleSeats = {
        v = 1;
        inherit targets;
        ordinary = {
          kinds = cfg.ordinaryKinds;
          queues = ordinaryQueues;
        };
        roles = lib.mapAttrs' (
          name: r:
          lib.nameValuePair r.form {
            inherit name;
            inherit (r) seat regiment title;
          }
        ) minted;
        cross_regiment = lib.sort lib.lessThan (
          lib.unique (
            lib.mapAttrsToList (_: r: r.form) (
              lib.filterAttrs (
                _: r:
                lib.elem r.seat [
                  "king"
                  "inspector"
                  "edge"
                ]
                || r.crossRegiment
              ) minted
            )
            ++ lib.concatMap (t: [
              t.executor
              t.verifier
            ]) (lib.attrValues targets)
          )
        );
      };

      queueWatch = pkgs.callPackage ../tools/figaro-queue-watch { };
      seatFailover = pkgs.callPackage ../tools/figaro-seat-failover { };
      failoverAlarm = pkgs.callPackage ../tools/figaro-failover-alarm { };
      wakeKing = pkgs.writeShellScriptBin "wake-king" ''
        exec ${failoverAlarm}/bin/figaro-wake-king --king ${rootForm} --routes ${lib.concatStringsSep "," failover.alarm.wakeRoutes} --tell=${lib.concatStringsSep "," failoverSeats.second_readers} "$@"
      '';
      alarmed = failover.enable && failover.alarm.enable;

      failoverSeats =
        let
          held = seat: lib.attrValues (lib.filterAttrs (_: r: r.seat == seat) minted);
          first = [
            "king"
            "executor"
            "edge"
          ];
          startsSwitches =
            r:
            lib.elem r.seat [
              "executor"
              "edge"
            ];
          verifiersOf =
            r: lib.unique (map (t: t.verifier) (lib.filter (t: t.executor == r.form) (lib.attrValues targets)));
          seatOf =
            r:
            {
              name = r.title;
              inherit (r) form;
            }
            // lib.optionalAttrs (startsSwitches r) {
              quiet = true;
              tell = if r.seat == "edge" then verifiersOf r else map (e: e.form) (held "edge");
            };
        in
        {
          king = rootForm;
          inherit (failover) outfit provider;
          second_readers = map (
            name:
            if !minted ? ${name} then
              throw "my.kingdom.seatFailover.secondReaders names ${name}, which is no minted role"
            else if minted.${name}.form == rootForm then
              throw "my.kingdom.seatFailover.secondReaders names ${name}, the king himself, who is the one they stand in for"
            else
              minted.${name}.form
          ) failover.secondReaders;
          seats =
            map seatOf (
              lib.concatMap held first ++ lib.attrValues (lib.filterAttrs (_: r: !lib.elem r.seat first) minted)
            )
            ++ failover.extraSeats;
        }
        // lib.optionalAttrs alarmed {
          alarm_state = "${hm.config.xdg.stateHome}/figaro-failover-alarm/alarm.json";
        };
    in
    {
      options.my.kingdom.seatFailover = {
        enable = lib.mkEnableOption "the figaro-seat-failover timer, which finds role seats whose last turn died of quota or sign-in; without act it only logs what it would do";
        act = lib.mkOption {
          type = lib.types.bool;
          default = false;
          description = "Move such a seat to seatFailover.outfit, once per failure, and tell the king. Off is the shadow.";
        };
        texts = lib.mkOption {
          type = lib.types.listOf (
            lib.types.enum [
              "held"
              "minter"
              "userinfo"
              "expired"
              "limit"
            ]
          );
          default = [
            "held"
            "minter"
            "userinfo"
            "expired"
            "limit"
          ];
          description = "The rou2 refusals that count although figaro files them as provider_error. Empty once figaro types them.";
        };
        secondTry = lib.mkOption {
          type = lib.types.bool;
          default = true;
          description = "Ask a seat to go on once before it is moved, when the refusal may clear by itself.";
        };
        outfit = lib.mkOption {
          type = lib.types.str;
          default = "default-copilot";
        };
        provider = lib.mkOption {
          type = lib.types.str;
          default = "copilot";
          description = "The provider the outfit names; a seat already on it is never moved.";
        };
        secondReaders = lib.mkOption {
          type = lib.types.listOf lib.types.str;
          default = [ ];
          description = "Role names that also get a message the king has not received within ten minutes, for when his own seat is the dead one.";
        };
        extraSeats = lib.mkOption {
          default = [ ];
          description = "Role forms to watch that the roster does not declare. They come last when many seats fail at once.";
          type = lib.types.listOf (
            lib.types.submodule {
              options = {
                name = lib.mkOption { type = lib.types.str; };
                form = lib.mkOption { type = lib.types.strMatching "@([0-9a-f]{8}|[0-9a-f]{32})"; };
              };
            }
          );
        };
        alarm = {
          enable = lib.mkEnableOption "the figaro-failover-alarm timer, which tells the king when the failover is silent, paused or stuck, and calls a person through herald if he does not answer. It moves no seat";
          route = lib.mkOption {
            type = lib.types.strMatching "[a-z0-9][a-z0-9-]*";
            description = "The herald route that gets the one message of an episode. No default: a home that enables the alarm says whom it wakes.";
          };
          wakeRoutes = lib.mkOption {
            type = lib.types.nonEmptyListOf (lib.types.strMatching "[a-z0-9][a-z0-9_-]*");
            description = "Outfits wake-king asks for a short answer, in order. It moves the king to the first that answers and is not where he failed. No default: name every route he may run on.";
          };
          hush = lib.mkOption {
            type = lib.types.strMatching "[A-Za-z0-9%/._-]+";
            default = "%h/go/bin/hush";
            description = "The hush that signs the message in to herald.";
          };
        };
      };

      options.my.kingdom.clockDelivery = {
        enable = lib.mkEnableOption "the figaro-clock-deliver timer, which posts the clock's stream to scope-ingest and lets the clock prune and judge ack_missing";
        tokenCommand = lib.mkOption {
          type = lib.types.strMatching "[^'\"\\$%\n\r]*(%h[^'\"\\$%\n\r]*)*";
          default = "%h/go/bin/hush oauth get figscope-drop";
          description = "Command printing the figscope-drop bearer token, as figscope's forwarder runs it. One line, no quotes, backslashes or dollars; %h is the only specifier. It runs at every delivery, every five minutes, so it must read a cached token and not mint one. Of the home and the runtime directory it sees only %h/go/bin/hush, hush.toml, the profile and hush's agent socket.";
        };
      };

      options.my.kingdom.mode = lib.mkOption {
        type = lib.types.enum [ "apply" ];
        description = "apply writes roles.json and the role outfits into figaro's config dir and installs figaro-apply. No default: a home that declares roles says what it does with them.";
      };

      options.my.roles = {
        roles = lib.mkOption {
          default = { };
          description = "Every role figaro-apply keeps; anything else is a lane, never a role.";
          type = lib.types.attrsOf (
            lib.types.submodule {
              options = {
                form = lib.mkOption {
                  type = lib.types.nullOr lib.types.str;
                  default = null;
                  description = "The role form. A seat the charter declares before its form is minted has none; figaro-apply skips it and roles.json lists it as unminted.";
                };
                seat = lib.mkOption {
                  type = lib.types.enum [
                    "king"
                    "strategist"
                    "knight"
                    "lead"
                    "inspector"
                    "edge"
                    "executor"
                  ];
                  description = "What kind of seat this is; fan-out limits are allowed only on strategist, knight, edge and executor seats.";
                };
                regiment = lib.mkOption {
                  type = lib.types.nullOr (lib.types.strMatching "[a-z][a-z0-9-]*");
                  default = null;
                };
                reportsTo = lib.mkOption {
                  type = lib.types.nullOr lib.types.str;
                  default = null;
                  description = "The declared role this seat reports to, written as chartered.reports-to (its form).";
                };
                reviewers.max_children = lib.mkOption {
                  type = lib.types.nullOr lib.types.ints.unsigned;
                  default = null;
                  description = "The Inspector's limit for each reviewer role it mints at runtime.";
                };
                title = lib.mkOption { type = lib.types.str; };
                crossRegiment = lib.mkOption {
                  type = lib.types.bool;
                  default = false;
                  description = "A receipt in another regiment's order may name this role the next owner. King, inspector and edge seats always may.";
                };
                charter = lib.mkOption {
                  type = lib.types.nullOr (lib.types.either lib.types.str lib.types.path);
                  default = null;
                };
                outfits = lib.mkOption {
                  type = lib.types.nullOr (lib.types.listOf lib.types.str);
                  default = null;
                  description = "Outfits the role's figaros may dress in, as system.grants.outfits.";
                };
                lanes = lib.mkOption {
                  type = lib.types.attrsOf lib.types.str;
                  default = { };
                  description = "Lane name to its captains-log index, written as lanes.<name>.";
                };
                index = lib.mkOption {
                  type = lib.types.nullOr lib.types.str;
                  default = null;
                  description = "The role's own captains-log index, for a role with no lanes.";
                };
                standing = lib.mkOption {
                  type = lib.types.attrsOf lib.types.str;
                  default = { };
                };
                fanout = {
                  min_children = lib.mkOption {
                    type = lib.types.nullOr lib.types.ints.unsigned;
                    default = null;
                    description = "system.fanout.min_children on the role: the floor its holder is meant to keep (reported short, never refused; 2026/11/26/min-children-proposal.md).";
                  };
                  max_children = lib.mkOption {
                    type = lib.types.nullOr lib.types.ints.unsigned;
                    default = null;
                    description = "system.fanout.max_children on the role: its holder is bound by it across succession.";
                  };
                  quota = lib.mkOption {
                    type = lib.types.nullOr lib.types.ints.unsigned;
                    default = null;
                    description = "system.fanout.quota on the role: a ceiling on its holder's whole subtree.";
                  };
                };
              };
            }
          );
        };
        forms = lib.mkOption {
          default = { };
          description = "Queue forms: work orders live on these, not on role forms. Each is drawn under a role and studied by the roles that claim from it.";
          type = lib.types.attrsOf (
            lib.types.submodule {
              options = {
                form = lib.mkOption {
                  type = lib.types.nullOr lib.types.str;
                  default = null;
                  description = "The form; none until it is minted, and then figaro-apply skips it.";
                };
                title = lib.mkOption { type = lib.types.str; };
                under = lib.mkOption {
                  type = lib.types.str;
                  description = "The declared role this form is drawn under.";
                };
                studiedBy = lib.mkOption {
                  type = lib.types.listOf lib.types.str;
                  description = "Declared roles that study this form and claim from it.";
                };
                kinds = lib.mkOption {
                  type = lib.types.listOf (
                    lib.types.enum [
                      "work"
                      "handoff"
                      "review"
                      "deploy"
                    ]
                  );
                };
                priority = lib.mkOption {
                  type = lib.types.bool;
                  default = false;
                  description = "Entries are a priority map (the Inspector's review requests).";
                };
              };
            }
          );
        };
        standing = lib.mkOption {
          type = lib.types.attrsOf lib.types.str;
          default = { };
          description = "standing.<name> on every role; a role's own wins by name.";
        };
        handoffRoot = lib.mkOption {
          type = lib.types.str;
          default = "${hm.config.home.homeDirectory}/.captains-log";
          description = "figaro-roles-handoff-check warns about a role whose live handoff lies outside this tree. It only reads; the charter never writes handoff.";
        };
        orchestration = lib.mkOption {
          type = lib.types.nullOr lib.types.str;
          default = null;
          description = "orchestration.policy on every role.";
        };
        ordinaryKinds = lib.mkOption {
          type = lib.types.listOf (lib.types.strMatching "[a-z][a-z0-9-]*");
          default = [ ];
          description = "Entry kinds that are ordinary work: on its owner regiment's handoff queue such an entry may go from review to verified, verified by that regiment's knight. Any other kind, or none, is not ordinary.";
        };
        handoffTargets = lib.mkOption {
          default = { };
          description = "Each declared deployment target's designated executor and verifier, by role name; an authorized receipt must name exactly this pair. Rendered into role-seats.json as role forms.";
          type = lib.types.attrsOf (
            lib.types.submodule {
              options = {
                executor = lib.mkOption { type = lib.types.str; };
                verifier = lib.mkOption { type = lib.types.str; };
              };
            }
          );
        };
        queueContract = lib.mkOption {
          type = lib.types.nullOr lib.types.str;
          default = null;
          description = "Where the work-order contract is written; every queue role names it as queue-contract.contract.";
        };
        claimRules = lib.mkOption {
          type = lib.types.either lib.types.str lib.types.path;
          default = ''
            Work orders live under queue.<id> on the queue forms this role studies (chartered.studies), about 1 KB each; each form's queue-contract names the fields.
            - An id is a handcrafted codename: two hyphenated lowercase words, unique on this form (queue.amber-falcon). Order is by priority, then state_at.
            - Anyone may post: one new queue.<id> with state posted, source, requested_by and owner. A poster writes nothing outside queue.**.
            - Only a holder of the owner role claims: one write of claimed_by {role, aria, at, lease_until} and state claimed, conditional on the version it read. If the version moved, read again and never overwrite another claim:
                v=$(figaro state show --id @<form> --version)
                figaro state show --id @<form> -j   (queue.<id>.claimed_by must be empty)
                figaro set --id @<form> --if-version "$v" queue.<id>.claimed_by '{"role": ..., "aria": ..., "at": ..., "lease_until": ...}'
              A refused write means someone else wrote first.
            - Renew the lease before lease_until. An expired lease may be claimed again.
            - The claimant alone moves the state on (blocked, review, done, cancelled) and stamps state_at.
            - The lead owns the tree: it alone writes parent, children and amendments, and amends the plan as work lands.
            - Text past an entry's size goes to body {uri, sha256, bytes}, an immutable blob; a change is a new blob.
            - attention owner means the King tells the owner.
            - done and cancelled entries leave the live state after the grace period.'';
          description = "Claim rules every queue role's charter carries under Work orders.";
        };
        reviewRules = lib.mkOption {
          type = lib.types.either lib.types.str lib.types.path;
          default = ''
            Review requests are a priority map.
            - While the Inspector is at its child limit, entries wait. Only an entry with a live reviewer carries review.reviewer_role.
            - Reviewer roles are minted here at runtime, one per review, and never declared in the charter.
            - When a review closes its reviewer retires, and the waiting entry with the highest priority gets the next reviewer.
            - Only the Knight that commissioned a review acts on its feedback; its fan-out forks may study the review.'';
          description = "Rules the priority (review) queue's charter adds.";
        };
      };

      config = lib.mkIf (cfg.roles != { }) {
        assertions =
          map (f: {
            assertion = false;
            message = "my.roles: ${f}";
          }) faults
          ++ lib.optional failover.enable {
            assertion = rootForm != null;
            message = "my.kingdom.seatFailover: no minted king, so nobody would be told of a move";
          }
          ++ lib.optional failover.alarm.enable {
            assertion = failover.enable;
            message = "my.kingdom.seatFailover.alarm watches a failover that is not enabled";
          };

        home.packages = lib.mkIf applies (
          lib.optional failover.enable seatFailover
          ++ lib.optionals alarmed [
            failoverAlarm
            wakeKing
          ]
          ++ [
            (pkgs.callPackage ../tools/figaro-apply { })
            queueWatch
            (pkgs.writeShellApplication {
              name = "figaro-roles-handoff-check";
              runtimeInputs = [ pkgs.jq ] ++ lib.optional (figaroPkg != null) figaroPkg;
              text = ''
                roles=''${1:-''${XDG_CONFIG_HOME:-$HOME/.config}/figaro/roles.json}
                root=${lib.escapeShellArg cfg.handoffRoot}
                jq -r '.roles[] | "\(.name) \(.form)"' "$roles" | while read -r name form; do
                  handoff=$(figaro state show --id "$form" -j 2>/dev/null | jq -r '.handoff // empty') || handoff=""
                  case "$handoff" in
                    "" | "$root"/*) ;;
                    *) echo "warn: $name ($form) handoff $handoff is not under $root" ;;
                  esac
                done
              '';
            })
          ]
        );

        xdg.configFile = lib.mkIf applies (
          {
            "figaro/roles.json".text = builtins.toJSON manifest;
            "figaro/role-seats.json".text = builtins.toJSON roleSeats;
          }
          // lib.mapAttrs' (
            name: r:
            lib.nameValuePair "figaro/outfits/role-${name}.toml" {
              source = toml.generate "outfit-role-${name}.toml" (keysOf name r);
            }
          ) minted
          // lib.mapAttrs' (
            name: f:
            lib.nameValuePair "figaro/outfits/role-form-${name}.toml" {
              source = toml.generate "outfit-role-form-${name}.toml" (formKeysOf f);
            }
          ) mintedForms
        );

        systemd.user.services.figaro-queue-watch = lib.mkIf applies {
          Unit.Description = "Tell each queue form's owner and studiers that its open entries changed";
          Service = {
            Type = "oneshot";
            ExecStart = "${lib.getExe queueWatch} --manifest ${hm.config.xdg.configHome}/figaro/roles.json --state ${hm.config.xdg.stateHome}/figaro-queue-watch";
            Environment = [ "PATH=${hm.config.home.profileDirectory}/bin" ];
            TimeoutStartSec = "2min";
          };
        };

        systemd.user.timers.figaro-queue-watch = lib.mkIf applies {
          Unit.Description = "Watch the queue forms every five minutes";
          Timer = {
            OnActiveSec = "2min";
            OnUnitActiveSec = "5min";
          };
          Install.WantedBy = [ "timers.target" ];
        };

        systemd.user.services.figaro-clock-watch = lib.mkIf applies {
          Unit.Description = "Judge leases, receipts and sources with read-only figaro calls";
          Service = {
            Type = "oneshot";
            ExecStart = "${lib.getExe queueWatch} --clock --manifest ${hm.config.xdg.configHome}/figaro/roles.json --state ${hm.config.xdg.stateHome}/figaro-clock-watch${lib.optionalString delivery.enable " --delivery ${hm.config.xdg.stateHome}/figaro-clock-deliver"}${lib.optionalString failover.enable " --failover ${hm.config.xdg.stateHome}/figaro-seat-failover"}";
            Environment = [
              "PATH=${hm.config.home.profileDirectory}/bin"
              "FIGARO_NO_SELF_SPAWN=1"
            ];
            TimeoutStartSec = "2min";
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
        };

        systemd.user.timers.figaro-clock-watch = lib.mkIf applies {
          Unit.Description = "Run the read-only clock check every five minutes";
          Timer = {
            OnActiveSec = "3min";
            OnUnitActiveSec = "5min";
          };
          Install.WantedBy = [ "timers.target" ];
        };

        systemd.user.services.figaro-seat-failover = lib.mkIf (applies && failover.enable) {
          Unit.Description = "Move role seats whose last turn died of quota or sign-in to another provider";
          Service = {
            Type = "oneshot";
            ExecStart = "${lib.getExe seatFailover} run${lib.optionalString failover.act " --act"} --seats ${pkgs.writeText "failover-seats.json" (builtins.toJSON failoverSeats)} --texts=${lib.concatStringsSep "," failover.texts} --second-try=${lib.boolToString failover.secondTry} --state ${hm.config.xdg.stateHome}/figaro-seat-failover";
            Environment = [
              "PATH=${hm.config.home.profileDirectory}/bin"
              "FIGARO_NO_SELF_SPAWN=1"
            ];
            TimeoutStartSec = "2min";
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
        };

        systemd.user.timers.figaro-seat-failover = lib.mkIf (applies && failover.enable) {
          Unit.Description = "Check the role seats every two minutes";
          Timer = {
            OnActiveSec = "1min";
            OnUnitActiveSec = "2min";
            AccuracySec = "10s";
          };
          Install.WantedBy = [ "timers.target" ];
        };

        systemd.user.services.figaro-failover-alarm = lib.mkIf (applies && alarmed) {
          Unit = {
            Description = "Tell the king, and then a person, that the seat failover is silent";
            Wants = [ "figaro-failover-alarm-agent.service" ];
            After = [ "figaro-failover-alarm-agent.service" ];
          };
          Service = {
            Type = "oneshot";
            ExecStart = "${lib.getExe failoverAlarm} run --king ${rootForm} --failover-state ${hm.config.xdg.stateHome}/figaro-seat-failover --state ${hm.config.xdg.stateHome}/figaro-failover-alarm --spare %t/figaro-failover-alarm --route ${failover.alarm.route} --hush ${failover.alarm.hush}${lib.optionalString failover.act " --act"}";
            Environment = [
              "PATH=${hm.config.home.profileDirectory}/bin"
              "FIGARO_NO_SELF_SPAWN=1"
              "DBUS_SESSION_BUS_ADDRESS=unix:path=/nonexistent"
            ];
            TimeoutStartSec = "6min";
            UMask = "0077";
            ProtectSystem = "strict";
            ProtectHome = "read-only";
            StateDirectory = "figaro-failover-alarm";
            RuntimeDirectory = "figaro-failover-alarm";
            RuntimeDirectoryPreserve = true;
            NoNewPrivileges = true;
            PrivateTmp = true;
            PrivateDevices = true;
            TemporaryFileSystem = "/dev/shm";
            LockPersonality = true;
            RestrictSUIDSGID = true;
            RestrictAddressFamilies = "AF_UNIX AF_INET AF_INET6";
            SystemCallArchitectures = "native";
          };
        };

        systemd.user.services.figaro-failover-alarm-agent = lib.mkIf (applies && alarmed) {
          Unit.Description = "Make sure hush's agent runs before the failover alarm needs it";
          Service = {
            Type = "oneshot";
            ExecStart = "${pkgs.writeShellScript "hush-agent-up" "\"$1\" status --check || exec \"$1\" up -d"} ${failover.alarm.hush}";
            Environment = [ "PATH=${hm.config.home.profileDirectory}/bin" ];
            KillMode = "process";
            TimeoutStartSec = "1min";
            UMask = "0077";
          };
        };

        systemd.user.timers.figaro-failover-alarm = lib.mkIf (applies && alarmed) {
          Unit.Description = "Check the seat failover every five minutes";
          Timer = {
            OnActiveSec = "3min";
            OnUnitActiveSec = "5min";
            AccuracySec = "10s";
          };
          Install.WantedBy = [ "timers.target" ];
        };

        systemd.user.services.figaro-clock-deliver = lib.mkIf (applies && delivery.enable) {
          Unit.Description = "Post the clock's snapshot and unacked events to scope-ingest and record the ack";
          Service = {
            Type = "oneshot";
            ExecStart = "${lib.getExe queueWatch} --deliver --clock-state ${hm.config.xdg.stateHome}/figaro-clock-watch --state ${hm.config.xdg.stateHome}/figaro-clock-deliver --token-command '${delivery.tokenCommand}'";
            Environment = [
              "PATH=${hm.config.home.profileDirectory}/bin"
              "DBUS_SESSION_BUS_ADDRESS=unix:path=/nonexistent"
            ];
            TimeoutStartSec = "2min";
            UMask = "0077";
            ProtectSystem = "strict";
            ProtectHome = "tmpfs";
            StateDirectory = "figaro-clock-deliver";
            BindPaths = "${hm.config.xdg.stateHome}/figaro-clock-deliver";
            BindReadOnlyPaths = [
              "-${hm.config.xdg.stateHome}/figaro-clock-watch"
              "-${hm.config.home.profileDirectory}"
              "-${hm.config.xdg.configHome}/hush/hush.toml"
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
        };

        systemd.user.timers.figaro-clock-deliver = lib.mkIf (applies && delivery.enable) {
          Unit.Description = "Deliver the clock's stream every five minutes";
          Timer = {
            OnActiveSec = "4min";
            OnUnitActiveSec = "5min";
          };
          Install.WantedBy = [ "timers.target" ];
        };
      };
    };
}
