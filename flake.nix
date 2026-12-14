{
  description = "Agent Elevator";

  inputs = {
    nixpkgs.url = "flake:nixpkgs";
    flake-utils.url = "github:numtide/flake-utils";
  };

  outputs = { self, nixpkgs, flake-utils }:
    flake-utils.lib.eachDefaultSystem (system:
      let
        pkgs = nixpkgs.legacyPackages.${system};

        agent-elevator = pkgs.buildGoModule {
          pname = "agent-elevator";
          version = "0.1.0";

          src = ./.;

          vendorHash = null;

          env.CGO_ENABLED = 0;

          ldflags = [
            "-s"
            "-w"
            "-X main.notifySendPath=${pkgs.libnotify}/bin/notify-send"
            "-X main.wlCopyPath=${pkgs.wl-clipboard}/bin/wl-copy"
            "-X main.notifyIcon=${placeholder "out"}/share/icons/hicolor/scalable/apps/agent-elevator.svg"
          ];

          postInstall = ''
            install -Dm644 assets/agent-elevator.svg $out/share/icons/hicolor/scalable/apps/agent-elevator.svg
          '';

          meta = {
            description = "Let sandboxed agents run commands outside their sandbox, gated by a one-time code";
            homepage = "https://github.com/abmantis/agent-elevator";
            mainProgram = "elevator";
          };
        };
      in
      {
        packages = {
          default = agent-elevator;
          agent-elevator = agent-elevator;
        };

        devShells.default = pkgs.mkShell {
          buildInputs = with pkgs; [
            go
            gopls
            libnotify
            wl-clipboard
          ];
        };
      }
    );
}
