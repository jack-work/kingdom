{ buildGoModule }:
buildGoModule {
  pname = "figaro-queue-watch";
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
  '';
  checkFlags = [ "-race" ];
  meta.mainProgram = "figaro-queue-watch";
}
