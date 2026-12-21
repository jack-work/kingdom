{ buildGoModule, git }:
buildGoModule {
  pname = "figaro-receipt";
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
  nativeCheckInputs = [ git ];
  meta.mainProgram = "figaro-receipt";
}
