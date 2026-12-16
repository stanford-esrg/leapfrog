#!/usr/bin/env bash
# Replay a leapfrog crawl in pywb.
#
#   scripts/replay.sh <warc-dir> [port]
#
# Indexes every finished LEAPFROG-*.warc.gz in <warc-dir> into a pywb
# collection under <warc-dir>/replay (WARCs are symlinked, not copied), then
# serves it at http://localhost:<port>/leapfrog/ (default port 8080).
#
# Needs pywb: python3 -m venv .pywb-venv && .pywb-venv/bin/pip install pywb==2.11.1
# (or set PYWB_BIN to the directory holding wb-manager and wayback).
set -euo pipefail

if [ $# -lt 1 ]; then
    sed -n '2,11p' "$0" | sed 's/^# \{0,1\}//'
    exit 2
fi

warc_dir=$(cd "$1" && pwd)
port=${2:-8080}
here=$(cd "$(dirname "$0")" && pwd)
collection=leapfrog

bin=${PYWB_BIN:-}
if [ -z "$bin" ]; then
    if [ -x "$here/../.pywb-venv/bin/wb-manager" ]; then
        bin="$here/../.pywb-venv/bin"
    elif command -v wb-manager >/dev/null; then
        bin=$(dirname "$(command -v wb-manager)")
    else
        echo "pywb not found. Install it with:" >&2
        echo "  python3 -m venv .pywb-venv && .pywb-venv/bin/pip install pywb==2.11.1" >&2
        exit 1
    fi
fi
python="$bin/python3"
[ -x "$python" ] || python=python3

shopt -s nullglob
warcs=("$warc_dir"/LEAPFROG-*.warc.gz)
shopt -u nullglob
if [ ${#warcs[@]} -eq 0 ]; then
    echo "no finished LEAPFROG-*.warc.gz files in $warc_dir" >&2
    exit 1
fi

replay_dir="$warc_dir/replay"
mkdir -p "$replay_dir"
cd "$replay_dir"
[ -d "collections/$collection" ] || "$bin/wb-manager" init "$collection" >/dev/null
# wayback reads ./config.yaml and, without one, prints the missing-file error
# before falling back to its defaults. An existing file is left alone.
[ -e config.yaml ] || printf '# pywb settings for scripts/replay.sh; pywb defaults otherwise.\nframed_replay: true\n' > config.yaml

links=()
for warc in "${warcs[@]}"; do
    link="collections/$collection/archive/$(basename "$warc")"
    [ -e "$link" ] || ln -s "$warc" "$link"
    links+=("$link")
done

echo "indexing ${#links[@]} WARC file(s)..."
"$python" "$here/pywb_index.py" "$replay_dir" "$collection" "${links[@]}"

echo "replay: http://localhost:$port/$collection/<url>, e.g. http://localhost:$port/$collection/https://en.wikipedia.org/wiki/Web_archiving"
exec "$bin/wayback" -p "$port"
