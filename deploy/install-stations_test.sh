#!/bin/sh
set -eu
cd "$(dirname "$0")/.."
DEPLOY_STATIONS_LIB=1
# shellcheck disable=SC1091
. ./deploy/install-stations.sh

fail() { echo "FAIL: $*" >&2; exit 1; }

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
printf '%s\n' '# comment' '' '192.168.1.204	abcdef' > "$tmp/inv"
got=$(parse_inventory "$tmp/inv")
[ "$got" = "192.168.1.204	abcdef" ] || fail "parse: $got"

printf '%s\n' '192.168.1.204	abcdef' '192.168.1.204	ffffff' > "$tmp/dup"
if parse_inventory "$tmp/dup" >/dev/null 2>"$tmp/err"; then
  fail "duplicate ip must fail"
fi
grep -q abcdef "$tmp/err" && fail "token leaked into the error"

cfg=$(render_config "abcdef")
printf '%s\n' "$cfg" | grep -qx "hub_base_url: \"$HUB_BASE_URL\"" || fail "hub url"
printf '%s\n' "$cfg" | grep -qx 'agent_token: "abcdef"' || fail "token"
if printf '%s\n' "$cfg" | grep -q '^screens:'; then
  fail "deploy config must not list screens"
fi
printf '%s\n' "$cfg" | grep -qx 'broadcast_bind: "192.168.33.1"' || fail "bind"
printf '%s\n' "$cfg" | grep -qx 'stream_backend: "builtin"' || fail "stream_backend"
if printf '%s\n' "$cfg" | grep -q '^broadcast_bin:'; then
  fail "deploy config must not require broadcast_bin"
fi
printf '%s\n' "$cfg" | grep -qx 'voxel_apk: "/home/voxel/apk/voxel-debug.apk"' || fail "voxel_apk path"
if printf '%s\n' "$cfg" | grep -q '/home/stream/apk'; then
  fail "deploy config must not place APK under /home/stream"
fi

setup=$(remote_setup_script)
printf '%s\n' "$setup" | grep -q '/home/voxel/apk' || fail "setup must create /home/voxel/apk"
if printf '%s\n' "$setup" | grep -q '/home/stream'; then
  fail "setup must not create /home/stream"
fi
printf '%s\n' "$setup" | grep -q 'chmod o+x /home/voxel' || fail "setup must make /home/voxel traversable for mediateca"
printf '%s\n' "$setup" | grep -q 'install -d -m 0750 -o root -g mediateca /etc/mediateca-station' || fail "setup must make /etc/mediateca-station traversable by mediateca"

fake_root=$(mktemp -d)
mkdir -p "$fake_root/deploy"
if require_repo_apk "$fake_root" >/dev/null 2>"$tmp/apk-err"; then
  fail "require_repo_apk must fail without deploy/voxel-debug.apk"
fi
grep -q 'deploy/voxel-debug.apk' "$tmp/apk-err" || fail "missing apk error text"
printf 'apk' >"$fake_root/deploy/voxel-debug.apk"
got_apk=$(require_repo_apk "$fake_root") || fail "require_repo_apk with file"
[ "$got_apk" = "$fake_root/deploy/voxel-debug.apk" ] || fail "apk path: $got_apk"
rm -rf "$fake_root"

hosts=$(printf '%s\n' '127.0.0.1 localhost' "1.2.3.4 $HUB_HOSTNAME" | render_hosts_file)
printf '%s\n' "$hosts" | grep -qx '127.0.0.1 localhost' || fail "localhost dropped"
printf '%s\n' "$hosts" | grep -c "$HUB_HOSTNAME" | grep -qx 1 || fail "name count"
printf '%s\n' "$hosts" | grep -qx "$HUB_HOSTS_IP $HUB_HOSTNAME" || fail "hub line"

unit=$(render_unit)
printf '%s\n' "$unit" | grep -qx 'User=mediateca' || fail "user"
printf '%s\n' "$unit" | grep -qx 'ExecStart=/usr/local/bin/mediateca-station -config /etc/mediateca-station/config.yaml' || fail "exec"

echo "ok"
