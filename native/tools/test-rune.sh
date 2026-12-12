#!/usr/bin/env bash
# Run Rune's library tests with Lumen's vendored patches on Linux.
# The Cargo git checkout provides the pinned test sources and assets.
set -euo pipefail
cd "$(dirname "$0")/.."
rev=$(sed -n 's/^rune = .* rev = "\([0-9a-f]*\)".*/\1/p' Cargo.toml | head -1)
[[ ${#rev} == 40 ]] || { echo "Cannot find the Rune revision in Cargo.toml" >&2; exit 1; }
for checkout in "${CARGO_HOME:-$HOME/.cargo}"/git/checkouts/rune-*/"${rev:0:7}"; do
    if [[ -d "$checkout" ]] && [[ $(git -C "$checkout" rev-parse HEAD) == "$rev" ]]; then
        source_dir=$checkout
        break
    fi
done
if [[ -z ${source_dir:-} ]]; then
    echo "Run cargo fetch --locked first to get Rune $rev" >&2
    exit 1
fi

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
mkdir "$work/rune" "$work/runtime"
chmod 700 "$work/runtime"
git -C "$source_dir" archive "$rev:crates/rune" src assets README.md | tar -x -C "$work/rune"
cp -R vendor/rune/{src,shaders,build.rs,Cargo.toml} Cargo.lock "$work/rune/"
# Debug assertions enable Rune's retained-paint verifier and atlas checks.
cat >> "$work/rune/Cargo.toml" <<'TOML'

[dev-dependencies]
log = "0.4"
[profile.release.package.rune]
debug-assertions = true
opt-level = 1
[profile.release.package.rune-image]
debug-assertions = true
TOML
sed -n '/^\[patch\.crates-io\]/,$p' Cargo.toml >> "$work/rune/Cargo.toml"

export CARGO_TARGET_DIR="${CARGO_TARGET_DIR:-$PWD/target/rune-suite}"
export XDG_RUNTIME_DIR="$work/runtime" XDG_CONFIG_HOME="$work/config" XDG_DATA_HOME="$work/data"
export ALSA_CONFIG_PATH="$work/alsa.conf"
touch "$ALSA_CONFIG_PATH"
unset WAYLAND_DISPLAY
xvfb-run -a -s '-screen 0 1280x820x24 -nolisten tcp' dbus-run-session -- \
    cargo test --manifest-path "$work/rune/Cargo.toml" --lib --release --no-default-features \
    --features accessibility,dbus,embedded-fonts,metal-backend,svg,native-file-dialog,tooling \
    -- --test-threads="${RUST_TEST_THREADS:-4}" "$@"
