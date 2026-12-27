# Packaging the native app

Windows first. `.github/workflows/native.yml` builds, tests, renders a scene
headless and packages on every change to `native/`; its artifacts are
**unsigned** and are not releases.

## Windows

```sh
# Windows CI uses MSVC with the C runtime linked statically.
cargo build --profile dist --locked
packaging/windows/package.sh target/dist/lumen.exe <version> out/package

# Or cross-compile from Linux with MinGW.
cargo build --profile dist --locked --target x86_64-pc-windows-gnu
packaging/windows/package.sh target/x86_64-pc-windows-gnu/dist/lumen.exe <version> out/package
```

`package.sh` writes, for version `V`:

| File | What |
| --- | --- |
| `Lumen-Native-V-x64-setup.exe` | Lumen setup for the current user, with a choice of folder, Start menu entry and optional desktop shortcut |
| `Lumen-Native-V-x64-portable.zip` | `Lumen.exe` alone. It can't update itself |
| `Lumen-Native-V-SHA256SUMS.txt` | `sha256sum` of both, which the in-app updater checks |

It needs `makensis` (NSIS; on PATH, in NSIS's default folder on Windows, or
`MAKENSIS="wine /path/to/makensis.exe"` from Linux), `7z` and `sha256sum`.

The executable's icon (`frontend/electron/assets/icon.ico`), version
information and manifest (`windows/lumen.exe.manifest`: per-monitor DPI v2,
common controls 6, long paths, UTF-8) are compiled in by `build.rs`. Builds
stamp `LUMEN_BUILD_VERSION` when set (CI's version), else Cargo.toml's, and
bake in `DISCORD_CLIENT_ID` and `UPDATE_REPO_URL` like the Electron build
(environment first, then `native/.env`).

Interactive setup uses the client's own Rune window, fonts and controls
(`src/setup.rs`). NSIS extracts the client into its temporary directory and
runs it with `--lumen-setup <package> <destination>` before the normal app
startup. Install starts the same package with `/S` and an unquoted final
`/D=<destination>`. This worker stages the executable in the target folder,
replaces it, and registers the shortcuts and uninstaller. `--updated` also
bypasses the UI and preserves the user's desktop shortcut choice.

To smoke test the package, choose a folder with spaces, turn off the desktop
shortcut and install. Confirm that Open Lumen starts the installed app.
After quitting, run the package with `/S --updated` and verify that the
shortcut stays absent. Uninstall should leave unrelated files in place.

Until it replaces the Electron app, the installer puts the app in
`%LOCALAPPDATA%\Programs\Lumen Native` beside the Electron one; both read the
same settings in `%APPDATA%\Lumen`.

## macOS

```sh
# On a Mac, with rustup's cargo (Homebrew's ignores rust-toolchain.toml)
cargo build --profile dist --locked

packaging/macos/package.sh target/dist/lumen <version> out/package
```

`package.sh` writes `Lumen Native.app` and `Lumen-Native-V-<arch>-mac.zip`
(arm64, x64 or universal). The bundle carries the Electron app's icons
(`icon.icns`, and `Assets.car` for macOS 26's light, dark and tinted
variants), `macos/Info.plist` (Retina, the Local Network prompt's reason, the
id `com.lumen.music-library.native` so it sits beside the Electron app) and an
ad hoc signature. It needs the Xcode command line tools.

For one app that runs on both Apple silicon and Intel:

```sh
rustup target add aarch64-apple-darwin x86_64-apple-darwin
cargo build --profile dist --locked --target aarch64-apple-darwin
cargo build --profile dist --locked --target x86_64-apple-darwin
lipo -create -output target/lumen-universal \
  target/aarch64-apple-darwin/dist/lumen target/x86_64-apple-darwin/dist/lumen
packaging/macos/package.sh target/lumen-universal <version> out/package
```

The app isn't signed with a Developer ID or notarized: it opens on the Mac
that built it, but a downloaded copy is quarantined and Gatekeeper calls it
damaged until `xattr -dr com.apple.quarantine "Lumen Native.app"`. Both apps
read the same settings in `~/Library/Application Support/Lumen`. The updater
only knows the Windows installer.

Local playback appears in macOS Now Playing with artwork and a timeline.
Control Center and media keys can play, pause and change tracks. The seek
control is available once the duration is known. Pausing keeps the entry,
while signing out or controlling another device removes it.

The Now Playing timer returns to 0:00 each time Repeat One restarts a
track. The same applies to Repeat All when the queue has one track.
Lumen sends a fresh playback date so macOS can distinguish consecutive
starts while keeping the track duration and seek control available.

## Releases and updates

The in-app updater (`src/desktop/updater.rs`) looks at the repository's GitHub
releases: `main` follows stable releases, `dev` the `-dev.N` prereleases, the
channels release.yml already makes. A release offers the native app when it
carries `Lumen-Native-V-x64-setup.exe` and a SHA-256 for it (the
`SHA256SUMS` file, or GitHub's asset digest). Electron's installers and
`latest*.yml` sit beside them under their own names, so neither app's updater
sees the other's files.

To ship it, add a Windows job to release.yml that builds with
`LUMEN_BUILD_VERSION=${{ needs.prepare.outputs.version }}`, runs `package.sh`
and uploads the three files to the draft release with `gh release upload`,
before `publish`. The builds stay unsigned: Windows SmartScreen warns about an
unknown publisher, as it does for the Electron build.
