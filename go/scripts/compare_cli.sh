#!/bin/bash
# Run the Go subcommands and the Python/shell originals on the same inputs and
# diff the outputs. Needs python3 (with PyYAML) and a built mihomo-manager.
#   go build -o /tmp/mihomo-manager ./cmd/mihomo-manager
#   bash go/scripts/compare_cli.sh /tmp/mihomo-manager [python3]
set -u
BIN=${1:?usage: compare_cli.sh MIHOMO_MANAGER_BIN [PYTHON]}
PY=${2:-python3}
ROOT=$(cd "$(dirname "$0")/../.." && pwd)
MGR="$ROOT/remote-root/etc/mihomo/manager"
SCRIPTS="$ROOT/remote-root/etc/mihomo/scripts"
WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT
fail=0
check() { # name, python-output-file, go-output-file
    if cmp -s "$2" "$3"; then echo "same  $1"; else echo "DIFF  $1"; diff "$2" "$3" | head -20; fail=1; fi
}

# ---- .env: envutil.sh upsert_env/get_env vs `mihomo-manager env set/get`
VALUES=("plain" "has space" "it's" $'multi\nline' '$HOME' "中文" "" 'a"b' "x=y")
printf '# header\nexport KEEP=1\nSUB_URL_RAW=old\n' >"$WORK/py.env"
cp "$WORK/py.env" "$WORK/go.env"
i=0
for v in "${VALUES[@]}"; do
    k="K$i"; i=$((i + 1))
    ( export ENV_FILE="$WORK/py.env"; source "$SCRIPTS/envutil.sh"; PATH="$(dirname "$(command -v "$PY")"):$PATH" upsert_env "$k" "$v"; upsert_env SUB_URL_RAW "$v" )
    ENV_FILE="$WORK/go.env" "$BIN" env set "$k" "$v"
    ENV_FILE="$WORK/go.env" "$BIN" env set SUB_URL_RAW "$v"
    ( export ENV_FILE="$WORK/py.env"; source "$SCRIPTS/envutil.sh"; get_env "$k" ) >"$WORK/py.get.$k"
    ENV_FILE="$WORK/go.env" "$BIN" env get "$k" >"$WORK/go.get.$k"
    check "env get $k" "$WORK/py.get.$k" "$WORK/go.get.$k"
done
check "env file after upserts" "$WORK/py.env" "$WORK/go.env"
[ "$(stat -c %a "$WORK/go.env" 2>/dev/null || stat -f %Lp "$WORK/go.env")" = 600 ] && echo "same  env mode 600" || { echo "DIFF  env mode"; fail=1; }

# ---- notify-format (same state sequence through both)
n=0
for spec in "fail|1000" "fail|2000" "fail|260200" "ok|346600" "ok|346601" "info|400000" "warn|400001"; do
    level=${spec%%|*}; now=${spec#*|}; n=$((n + 1))
    "$PY" "$MGR/notify_format.py" --level "$level" --site "站点" --key sub --state-file "$WORK/py.state" --now "$now" -- "订阅更新失败" a b c d e >"$WORK/py.nf.$n"
    "$BIN" notify-format --level "$level" --site "站点" --key sub --state-file "$WORK/go.state" --now "$now" -- "订阅更新失败" a b c d e >"$WORK/go.nf.$n"
    check "notify-format #$n $level" "$WORK/py.nf.$n" "$WORK/go.nf.$n"
done
check "notify state file" "$WORK/py.state" "$WORK/go.state"
"$PY" "$MGR/notify_format.py" --level info -- "无 key" >"$WORK/py.nf.x"
"$BIN" notify-format --level info -- "无 key" >"$WORK/go.nf.x"
check "notify-format without key" "$WORK/py.nf.x" "$WORK/go.nf.x"

# ---- verify-asset
printf 'payload' | gzip >"$WORK/a.gz"
SHA=$(shasum -a 256 "$WORK/a.gz" | cut -d' ' -f1)
printf '{"assets":[{"name":"a.gz","digest":"sha256:%s"}]}' "$SHA" >"$WORK/ok.json"
printf '{"assets":[{"name":"a.gz","digest":"sha256:%064d"}]}' 0 >"$WORK/bad.json"
printf '{"assets":[]}' >"$WORK/none.json"
printf 'not json' >"$WORK/broken.json"
for meta in ok bad none broken missing; do
    for proxy in 0 1; do
        "$PY" "$SCRIPTS/verify_github_asset.py" "$WORK/a.gz" "$WORK/$meta.json" a.gz "$proxy" >"$WORK/py.va" 2>&1; echo "exit=$?" >>"$WORK/py.va"
        "$BIN" verify-asset "$WORK/a.gz" "$WORK/$meta.json" a.gz "$proxy" >"$WORK/go.va" 2>&1; echo "exit=$?" >>"$WORK/go.va"
        # JSON parser error wording differs between Python and Go; keep the prefix only
        sed -i.bak 's/资产信息：.*/资产信息：<parse error>/' "$WORK/py.va" "$WORK/go.va"
        check "verify-asset $meta $proxy" "$WORK/py.va" "$WORK/go.va"
    done
done
exit $fail
