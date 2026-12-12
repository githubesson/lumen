#!/usr/bin/env bash
# Exercise the real Go handlers without reading a user's data or configuration.
# Requires initdb, pg_ctl, psql, the pg_trgm extension, Go, and curl.
set -euo pipefail
cd "$(dirname "$0")/.."
if ! command -v initdb >/dev/null && command -v pg_config >/dev/null; then
    export PATH="$(pg_config --bindir):$PATH"
fi
for tool in initdb pg_ctl psql go curl python3; do
    command -v "$tool" >/dev/null || { echo "Missing $tool" >&2; exit 1; }
done
umask 077
dir=$(mktemp -d /tmp/lumen-bench-XXXXXXXX)
server_pid=
cleanup() {
    if [[ -n "$server_pid" ]]; then
        kill "$server_pid" 2>/dev/null || true
        wait "$server_pid" || true
    fi
    if [[ -f "$dir/db/postmaster.pid" ]]; then
        pg_ctl -D "$dir/db" -m fast -w stop >/dev/null
    fi
    rm -rf "$dir"
}
trap cleanup EXIT
trap 'exit 1' INT TERM
(cd ../backend && go build -mod=readonly -o "$dir/server" ./cmd/server)
# A private Unix socket, no TCP listener or shared PostgreSQL instance.
initdb -D "$dir/db" -U lumen --auth-local=trust --auth-host=scram-sha-256 --no-locale --encoding=UTF8 --no-sync >/dev/null
pg_ctl -D "$dir/db" -l "$dir/pg.log" -o "-h '' -p 19474 -k $dir -c shared_buffers=64MB -c jit=off" -w start >/dev/null
db="postgres://lumen@/postgres?sslmode=disable&host=$dir&port=19474"
mkdir "$dir/music" "$dir/cache"
python3 -c 'import secrets; print(secrets.token_hex(18))' >"$dir/password"
port=$(python3 -c 'import socket; s = socket.socket(); s.bind(("127.0.0.1", 0)); print(s.getsockname()[1])')
env -i PATH="$PATH" HOME="$dir" HTTP_ADDR="127.0.0.1:$port" MUSIC_PATH="$dir/music" \
    TRANSCODE_CACHE="$dir/cache" DATABASE_URL="$db" COOKIE_SECURE=false ADMIN_USERNAME=bench \
    ADMIN_PASSWORD="$(cat "$dir/password")" "$dir/server" >"$dir/server.log" 2>&1 &
server_pid=$!
if ! curl --noproxy '*' -fs --retry 20 --retry-connrefused --retry-delay 1 "http://127.0.0.1:$port/api/health" >/dev/null; then
    tail "$dir/server.log" >&2
    exit 1
fi
kill -0 "$server_pid"
psql -X -v ON_ERROR_STOP=1 "$db" -f tools/bench-fixture.sql >/dev/null
LUMEN_BENCH_PORT="$port" LUMEN_BENCH_DIR="$dir" python3 tools/bench.py --only live_library "$@"
