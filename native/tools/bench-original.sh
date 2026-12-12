#!/usr/bin/env bash
# Materialize the pinned client and overlay only the workload harness. The
# caller owns an empty scratch directory and keeps it until tests finish.
set -euo pipefail
cd "$(dirname "$0")/.."
dest=${1:?expected a new scratch directory}
test -d "$dest" && test -z "$(ls -A "$dest")" || { echo "Expected an empty directory" >&2; exit 1; }
rev=ce6181a4a054b3bb9b176c324e7dc66fe04847c0
git -C .. archive "$rev" native | tar xf - -C "$dest"
out="$dest/native/src"
for spec in core/downloads.rs:bench pages/mod.rs:workloads player/engine/mod.rs:bench images.rs:bench player/activity.rs:bench; do
    printf '\n#[cfg(test)]\nmod %s;\n' "${spec#*:}" >> "$out/${spec%:*}"
done
mkdir -p "$out/core/downloads" "$out/images"
cp src/pages/playlists/detail/bench.rs "$out/pages/playlists/detail/"
cp src/player/activity/bench.rs "$out/player/activity/"
cp src/player/engine/{bench,engine_tests}.rs "$out/player/engine/"
cp src/api/testing.rs "$out/api/"
# Wire the same test-only successful-response counters into the old transport.
sed '/^        Ok(Reply { status, content_type, total, etag, cache_control, body })/i\
        #[cfg(test)]\
        super::testing::traffic::record(status, body.len());
' "$out/api/client.rs" > "$out/api/client.rs.new"
mv "$out/api/client.rs.new" "$out/api/client.rs"
# Pre-change types and call sites. In particular, the old track download
# buffered Client::bytes() before writing the entire file.
sed 's@super::download_to_path(.*@std::fs::write(\&target, client.bytes(\&path).unwrap().0).unwrap();@' \
    src/core/downloads/bench.rs > "$out/core/downloads/bench.rs"
sed 's/disk::Cache::new(dir.clone(), DISK_BUDGET)/dir.clone()/' src/images/bench.rs > "$out/images/bench.rs"
sed -e 's/track_row::PlaySource::Shared(library::detail_queue)/library::detail_tracks/' \
    -e '/app.pages.favorites.loaded = true;/i\
    app.pages.favorites.rows = app.pages.favorites.tracks.clone();
' src/pages/workloads.rs > "$out/pages/workloads.rs"
