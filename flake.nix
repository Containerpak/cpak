{
  description = "cpak package manager";

  inputs.nixpkgs.url = "github:NixOS/nixpkgs/nixos-unstable";

  outputs = { self, nixpkgs }:
    let
      version = "2.14.23";
      vendorHash = "sha256-dserGIz81E6YGznhkJ0CUVdnMh/1T3HEM1KvlmVvK5s=";
      buildGoModuleFor = pkgs: pkgs.buildGo126Module.override {
        go = pkgs.go_1_26.overrideAttrs (final: previous: {
          version = "1.26.12";
          src = pkgs.fetchurl {
            url = "https://go.dev/dl/go${final.version}.src.tar.gz";
            hash = "sha256-e6hJwtfQxIXHm+RGcKNpMQbmwWrbNz2NUPkvW9EAPAE=";
          };
        });
      };
      systems = [ "x86_64-linux" "aarch64-linux" ];
      forAllSystems = nixpkgs.lib.genAttrs systems;
    in
    {
      packages = forAllSystems (system:
        let
          pkgs = nixpkgs.legacyPackages.${system};
        in
        rec {
          cpak = buildGoModuleFor pkgs {
            pname = "cpak";
            inherit version;
            src = ./.;
            inherit vendorHash;

            nativeBuildInputs = [ pkgs.pkg-config ];
            buildInputs = [
              pkgs.gtk3
              pkgs.libadwaita
              pkgs.qt6.qtbase
            ];
            dontWrapQtApps = true;

            preBuild = ''
              make UI_ADAPTERS=all ui-adapters
            '';
            overrideModAttrs = final: previous: {
              preBuild = "";
            };

            subPackages = [
              "."
              "cmd/cpak-storaged"
            ];

            ldflags = [
              "-s"
              "-w"
              "-X=main.version=v${version}"
              "-X=main.selfUpdateMode=disabled"
              "-X=github.com/mirkobrombin/cpak/pkg/desktopui.defaultBackend=auto"
              "-X=github.com/mirkobrombin/cpak/pkg/cpak.defaultSlirpPath=${pkgs.slirp4netns}/bin/slirp4netns"
            ];

            postInstall = ''
              install -Dm644 pkg/systemauthority/assets/it.cpak.SystemAuthority1.conf \
                "$out/share/dbus-1/system.d/it.cpak.SystemAuthority1.conf"
              substituteInPlace "$out/share/dbus-1/system.d/it.cpak.SystemAuthority1.conf" \
                --replace-fail '@SERVICEDIR@' ""

              install -Dm644 pkg/systemauthority/assets/it.cpak.SystemAuthority1.service \
                "$out/share/dbus-1/system-services/it.cpak.SystemAuthority1.service"
              substituteInPlace "$out/share/dbus-1/system-services/it.cpak.SystemAuthority1.service" \
                --replace-fail '@BINARY@' "$out/bin/cpak"

              install -Dm644 pkg/systemauthority/assets/cpak-system-authority.service \
                "$out/lib/systemd/system/cpak-system-authority.service"
              substituteInPlace "$out/lib/systemd/system/cpak-system-authority.service" \
                --replace-fail '@BINARY@' "$out/bin/cpak"

              install -Dm644 pkg/systemauthority/assets/it.cpak.system.policy \
                "$out/share/polkit-1/actions/it.cpak.system.policy"
              install -Dm644 pkg/systemauthority/assets/cpak-userns \
                "$out/etc/apparmor.d/cpak-userns"
              substituteInPlace "$out/etc/apparmor.d/cpak-userns" \
                --replace-fail '@BINARY@' "$out/bin/cpak"
              install -Dm644 cpak-icon.png "$out/share/icons/hicolor/512x512/apps/it.cpak.cpak.png"
            '';

            meta = {
              description = "Rootless package manager with per-application sandboxes";
              homepage = "https://cpak.it";
              license = nixpkgs.lib.licenses.lgpl21Only;
              mainProgram = "cpak";
              platforms = nixpkgs.lib.platforms.linux;
            };
          };
          default = cpak;
        });

      nixosModules.default = { config, lib, pkgs, ... }:
        let
          cfg = config.services.cpak;
        in
        {
          options.services.cpak = {
            enable = lib.mkEnableOption "cpak system authority";
            package = lib.mkOption {
              type = lib.types.package;
              default = self.packages.${pkgs.stdenv.hostPlatform.system}.cpak;
              description = "The cpak package to use.";
            };
          };

          config = lib.mkIf cfg.enable (lib.mkMerge [
            {
              environment.systemPackages = [ cfg.package ];
              security.polkit.enable = true;
              services.dbus.packages = [ cfg.package ];
              systemd.packages = [ cfg.package ];
            }
            (lib.mkIf config.security.apparmor.enable {
              security.apparmor.policies.cpak-userns.path = "${cfg.package}/etc/apparmor.d/cpak-userns";
            })
          ]);
        };

      checks = forAllSystems (system:
        let
          pkgs = nixpkgs.legacyPackages.${system};
        in
        {
          package = self.packages.${system}.cpak;
        }
        // nixpkgs.lib.optionalAttrs (system == "x86_64-linux") {
          nixos-module =
            let
              sandbox-test = buildGoModuleFor pkgs {
                pname = "cpak-sandbox-test";
                inherit version;
                src = ./.;
                inherit vendorHash;
                doCheck = false;
                buildPhase = ''
                  runHook preBuild
                  go test -c -o cpak-sandbox-test ./pkg/sandbox
                  runHook postBuild
                '';
                installPhase = ''
                  runHook preInstall
                  install -Dm755 cpak-sandbox-test "$out/bin/cpak-sandbox-test"
                  runHook postInstall
                '';
              };
            in
            pkgs.testers.runNixOSTest {
              name = "cpak";
              nodes.machine = { ... }: {
                imports = [ self.nixosModules.default ];
                services.cpak.enable = true;
                environment.systemPackages = [ sandbox-test ];
                users.users.cpak-test = {
                  isNormalUser = true;
                  createHome = true;
                };
              };
              testScript = ''
                machine.wait_for_unit("multi-user.target")
                machine.succeed("cpak --version | grep -Fx v${version}")
                machine.succeed("grep -aF '${pkgs.slirp4netns}/bin/slirp4netns' /run/current-system/sw/bin/cpak")
                machine.succeed("cpak system status")
                machine.succeed("cpak system setup")
                machine.succeed("busctl --system call org.freedesktop.DBus /org/freedesktop/DBus org.freedesktop.DBus StartServiceByName su it.cpak.SystemAuthority1 0")
                machine.succeed("busctl --system call org.freedesktop.DBus /org/freedesktop/DBus org.freedesktop.DBus NameHasOwner s it.cpak.SystemAuthority1 | grep -q true")
                machine.fail("cpak system remove")
                machine.succeed("runuser -u cpak-test -- cpak-sandbox-test -test.run '^TestSeccompAllowsNestedUserNamespacesWhenRequested$' -test.v | tee /tmp/cpak-sandbox-test.log")
                machine.succeed("grep -F -- '--- PASS: TestSeccompAllowsNestedUserNamespacesWhenRequested' /tmp/cpak-sandbox-test.log")
                machine.fail("grep -F -- '--- SKIP:' /tmp/cpak-sandbox-test.log")
              '';
            };
        });
    };
}
