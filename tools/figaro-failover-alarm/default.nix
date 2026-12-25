{ buildGoModule }:
buildGoModule {
  pname = "figaro-failover-alarm";
  version = "0.1.0";
  src = ./.;
  vendorHash = null;
  env.CGO_ENABLED = "0";
  ldflags = [
    "-s"
    "-w"
  ];
  preCheck = ''
    export CGO_ENABLED=1
    where=$(stat -f -c %T /dev/shm)
    [ "$where" = tmpfs ] || { echo "the tests want a tmpfs at /dev/shm, this is $where"; exit 1; }
    shm=$(mktemp -d /dev/shm/tests.XXXXXX)
    GOFLAGS+=" '-exec=env TMPDIR=$shm'"
    echo "the tests save their state in $shm, on $where"
  '';
  checkFlags = [ "-race" ];
  meta.mainProgram = "figaro-failover-alarm";
}
