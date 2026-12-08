{
  description = "wa — WhatsApp automation CLI + daemon (hexagonal Go, per-profile isolation)";

  inputs = {
    nixpkgs.url = "github:NixOS/nixpkgs/nixos-unstable";
    flake-utils.url = "github:numtide/flake-utils";
  };

  outputs = {
    self,
    nixpkgs,
    flake-utils,
    ...
  }: let
    # Version is injected via ldflags. If the flake is built from a
    # dirty tree the derivation gets `0.0.0-dirty`; when built from a
    # clean git ref (tag or commit) it becomes `self.shortRev` and the
    # resulting binary reports it via `wa --version`.
    versionFor = self:
      if self ? shortRev
      then self.shortRev
      else "0.0.0-dirty";

    # Cross-platform systems output. eachDefaultSystem wraps the per-
    # system block below so we get packages/apps/checks/devShells for
    # every default system (x86_64-linux, aarch64-linux, x86_64-darwin,
    # aarch64-darwin).
    perSystem = flake-utils.lib.eachDefaultSystem (system: let
      pkgs = nixpkgs.legacyPackages.${system};
      version = versionFor self;

      # Go 1.26.5 override. nixpkgs (incl. master as of 19/05/2026)
      # ships only 1.26.2; go.mod requires 1.26.5 to pull the stdlib
      # patches for GO-2026-5856 (crypto/tls — Encrypted Client Hello
      # privacy leak) and GO-2026-4970 (os — root escape via symlink +
      # trailing slash), both flagged reachable by govulncheck on
      # 17/07/2026, on top of GO-2026-5039 (net/textproto) and
      # GO-2026-5037 (crypto/x509) from the 20/06 audit and the earlier
      # CVE-2025-58189 / -47912 / -47913 / -58188 / -47911 / -47910 /
      # -47909 / -47908 set. Compiling Go from source in the Nix
      # sandbox adds ~7 min on a cold cache; result is binary-cached
      # in the same store path until nixpkgs catches up.
      #
      # NOTE: buildGoModule's `go` argument is captured by callPackage
      # at the outer scope, NOT by the inner mkDerivation args, so it
      # must be threaded through `.override`, not passed as an attr.
      go_1_26_5 = pkgs.go_1_26.overrideAttrs (_: rec {
        version = "1.26.5";
        __intentionallyOverridingVersion = true;
        src = pkgs.fetchurl {
          url = "https://go.dev/dl/go${version}.src.tar.gz";
          hash = "sha256-SVvkvIcXasVnOS5bQRar2YRm0z17SdQedkzMaXay3EI=";
        };
      });
      buildGoModule = pkgs.buildGoModule.override {go = go_1_26_5;};

      # The Go module build for both binaries. subPackages constrains
      # the build to the two main packages we ship, avoiding wasted
      # compilation of internal test harnesses. CGO is disabled per
      # constitution §IV — `modernc.org/sqlite` is the only SQLite
      # path.
      wa = buildGoModule {
        pname = "wa";
        inherit version;
        src = ./.;

        # IMPORTANT: this hash covers the module set the build actually
        # resolves, which is NOT the same thing as go.sum. A dependency
        # bump moves it, and so does the FIRST import of a module that
        # go.sum already carried as indirect — `nix flake check` then
        # fails on a branch whose go.mod and go.sum are byte-identical
        # to main (PR #322 imported golang.org/x/text/{runes,transform,
        # unicode/norm} and hit exactly that).
        #
        # Recompute after either kind of change:
        #   1. Set vendorHash = "sha256-lZOq2B46zxy/iz/d37U3HI/mYm1VtrGTi2f05ut5AAs=";
        #   2. nix build .#default (fails with "got: sha256-...")
        #   3. Paste the new hash here
        #
        # Renovate cannot update this automatically, so bumps are gated
        # by a manual `nix build` on the feature branch.
        #
        # Current hash includes the 2026-07-16 whatsmeow bump
        # (past the 2026-06-11 pin), the x/net 0.57.0 / x/sync 0.22.0 /
        # x/sys 0.47.0 / x/term 0.45.0 / x/text 0.40.0 train, the
        # x/text subpackages the caption folder imports, and the
        # cucumber/godog acceptance runner (test-only import, but
        # buildGoModule vendors the whole module graph regardless of
        # subPackages, so a test-only dependency still moves this hash).
        vendorHash = "sha256-lZOq2B46zxy/iz/d37U3HI/mYm1VtrGTi2f05ut5AAs=";

        subPackages = ["cmd/wa" "cmd/wad"];

        # Constitution §IV: CGO is forbidden. modernc.org/sqlite is
        # the only SQLite path; every Go dependency in go.sum is
        # CGO-free.
        env.CGO_ENABLED = "0";

        # Belt-and-braces: even though `go = go_1_26_5` already
        # satisfies go.mod's requirement, GOTOOLCHAIN=local prevents
        # Go from attempting any toolchain download inside the Nix
        # sandbox (which has no network).
        env.GOTOOLCHAIN = "local";

        ldflags = [
          "-s"
          "-w"
          "-X main.version=${version}"
          "-X main.commit=${self.rev or "dirty"}"
          "-X main.date=1970-01-01T00:00:00Z"
        ];

        # Don't run Go's vet as part of the Nix build — CI covers it,
        # and vet pulls in the full toolchain which adds 30+ seconds.
        doCheck = false;

        meta = with pkgs.lib; {
          description = "WhatsApp automation CLI + daemon (per-profile isolation)";
          longDescription = ''
            wa is a personal-account WhatsApp automation tool built on
            top of go.mau.fi/whatsmeow. It consists of two binaries:

              - wad: long-running daemon that owns the WhatsApp session,
                the SQLite ratchet store, and the websocket. Runs as a
                systemd user service (Linux) or launchd agent (macOS).

              - wa:  thin JSON-RPC client that speaks to wad over a
                unix socket. This is what shell scripts and Claude Code
                plugins actually invoke.

            Feature 008 adds per-profile isolation: multiple WhatsApp
            accounts run side-by-side with their own session.db,
            allowlist, audit log, rate limiter, and socket.
          '';
          homepage = "https://github.com/yolo-labz/wa";
          changelog = "https://github.com/yolo-labz/wa/releases/tag/v${version}";
          license = licenses.asl20;
          maintainers = [];
          mainProgram = "wa";
          platforms = platforms.linux ++ platforms.darwin;
        };
      };
    in {
      # `nix build .#default` / `nix build` produces both binaries
      # under result/bin/. `.#wa` and `.#wad` are aliases for the same
      # derivation (they both resolve to the multi-binary output).
      packages.default = wa;
      packages.wa = wa;
      packages.wad = wa;

      # `nix run .#wa -- send --to ...` and `nix run .#wad` work out
      # of the box.
      apps.default = {
        type = "app";
        program = "${wa}/bin/wa";
      };
      apps.wa = {
        type = "app";
        program = "${wa}/bin/wa";
      };
      apps.wad = {
        type = "app";
        program = "${wa}/bin/wad";
      };

      # `nix flake check` runs these. The "build" check reuses the
      # default package and is therefore cached after the first build;
      # CI can run `nix flake check` with almost no incremental cost
      # once the store is warmed.
      checks = {
        build = wa;
      };

      devShells.default = pkgs.mkShell {
        packages = with pkgs; [
          go_1_26_5
          gopls
          gotools
          gofumpt
          golangci-lint
          goreleaser
          git-cliff
          lefthook
          sqlite
          jq
          # README demo recording — scripts/record-demo.sh drives vhs over
          # docs/assets/wa-demo.tape. ffmpeg is vhs's encoder dependency on
          # this platform; without it the run dies at "Creating ... .gif".
          vhs
          ffmpeg
        ];

        env.GOTOOLCHAIN = "local";

        shellHook = ''
          echo "wa devshell — go $(go version | awk '{print $3}')"
          echo "  build:    go build ./cmd/wa ./cmd/wad"
          echo "  test:     go test -race ./..."
          echo "  lint:     golangci-lint run"
          echo "  format:   gofumpt -w ."
          echo "  nix:      nix build .#default && ./result/bin/wa --version"
          echo "  release:  goreleaser release --snapshot --clean --skip=publish"
        '';
      };

      formatter = pkgs.alejandra;
    });
  in
    perSystem
    // {
      # NixOS module. Users add `inputs.wa.nixosModules.default` to
      # their flake and enable via `services.wa.enable = true`. The
      # module installs the wad binary, creates a dedicated system
      # user, and provides a systemd service that runs wad with a
      # per-profile --profile flag.
      nixosModules.default = import ./nix/nixos-module.nix self;
      nixosModules.wa = import ./nix/nixos-module.nix self;

      # home-manager module. The opposite end of the same spectrum:
      # runs wad as a user-level systemd service in the user's home
      # dir, which is how most individual users will deploy it.
      homeManagerModules.default = import ./nix/home-manager-module.nix self;
      homeManagerModules.wa = import ./nix/home-manager-module.nix self;

      # Overlay for users who want to inject the package into an
      # existing nixpkgs overlay stack: `wa.overlays.default`.
      overlays.default = _final: prev: {
        wa = self.packages.${prev.system}.default;
      };
    };
}
