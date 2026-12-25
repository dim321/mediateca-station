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
printf '%s\n' "$cfg" | grep -qx 'voxel_apk: "/home/voxel/apk/voxel-mediastream.apk"' || fail "voxel_apk path"
printf '%s\n' "$cfg" | grep -qx 'stream_buffer_ms: 1500' || fail "stream_buffer_ms"
printf '%s\n' "$cfg" | grep -qx 'air_buffer_ms: 1500' || fail "air_buffer_ms"
if printf '%s\n' "$cfg" | grep -q '/home/stream/apk'; then
  fail "deploy config must not place APK under /home/stream"
fi

setup=$(remote_setup_script)
printf '%s\n' "$setup" | sh -n || fail "setup syntax"
printf '%s\n' "$setup" | grep -q '/home/voxel/apk' || fail "setup must create /home/voxel/apk"
if printf '%s\n' "$setup" | grep -q '/home/stream'; then
  fail "setup must not create /home/stream"
fi
printf '%s\n' "$setup" | grep -q 'chmod o+x /home/voxel' || fail "setup must make /home/voxel traversable for mediateca"
printf '%s\n' "$setup" | grep -q 'install -d -m 0750 -o root -g mediateca /etc/mediateca-station' || fail "setup must make /etc/mediateca-station traversable by mediateca"
printf '%s\n' "$setup" | grep -q 'apt_install wireguard' || fail "setup must install wireguard"
printf '%s\n' "$setup" | grep -q 'place_wg0_conf /etc/wireguard' || fail "setup must copy wg0.conf from voxel home"
printf '%s\n' "$setup" | grep -q 'find_voxel_wireguard_conf' || fail "setup must search voxel home for a WireGuard config"
printf '%s\n' "$setup" | grep -qx 'export LC_ALL=C.UTF-8' || fail "setup must pin locale"

fake_root=$(mktemp -d)
mkdir -p "$fake_root/deploy"
if require_repo_apk "$fake_root" >/dev/null 2>"$tmp/apk-err"; then
  fail "require_repo_apk must fail without deploy/voxel-release-1.1.11.apk"
fi
grep -q 'deploy/voxel-release-1.1.11.apk' "$tmp/apk-err" || fail "missing apk error text"
printf 'apk' >"$fake_root/deploy/voxel-release-1.1.11.apk"
got_apk=$(require_repo_apk "$fake_root") || fail "require_repo_apk with file"
[ "$got_apk" = "$fake_root/deploy/voxel-release-1.1.11.apk" ] || fail "apk path: $got_apk"
rm -rf "$fake_root"

hosts=$(printf '%s\n' '127.0.0.1 localhost' "1.2.3.4 $HUB_HOSTNAME" | render_hosts_file)
printf '%s\n' "$hosts" | grep -qx '127.0.0.1 localhost' || fail "localhost dropped"
printf '%s\n' "$hosts" | grep -c "$HUB_HOSTNAME" | grep -qx 1 || fail "name count"
printf '%s\n' "$hosts" | grep -qx "$HUB_HOSTS_IP $HUB_HOSTNAME" || fail "hub line"

unit=$(render_unit)
printf '%s\n' "$unit" | grep -qx 'User=mediateca' || fail "user"
printf '%s\n' "$unit" | grep -qx 'ExecStart=/usr/local/bin/mediateca-station -config /etc/mediateca-station/config.yaml' || fail "exec"

mac=aa:bb:cc:dd:ee:ff
if render_station_udev 'not-a-mac' >/dev/null 2>"$tmp/mac-err"; then
  fail "bad mac must fail"
fi
udev=$(render_station_udev "$mac")
printf '%s\n' "$udev" | grep -q "ATTR{address}==\"$mac\"" || fail "udev mac"
printf '%s\n' "$udev" | grep -q 'SUBSYSTEMS=="pci"' || fail "udev pci"
printf '%s\n' "$udev" | grep -q 'NAME="eth0"' || fail "udev eth0"
if printf '%s\n' "$udev" | grep -q 'NAME="uplink'; then
  fail "udev must not rename the USB uplink"
fi

link=$(render_station_link "$mac")
printf '%s\n' "$link" | grep -qx "MACAddress=$mac" || fail "link mac"
printf '%s\n' "$link" | grep -qx 'Name=eth0' || fail "link name"

np=$(render_station_netplan "$mac" networkd)
printf '%s\n' "$np" | grep -qx '  renderer: networkd' || fail "renderer"
printf '%s\n' "$np" | awk '
  $0 ~ /^    eth0:$/ { s="eth0" }
  $0 ~ /^    uplink_/ { s="uplink" }
  s=="eth0" && $0 ~ /192.168.33.1\/24/ { a=1 }
  s=="eth0" && $0 ~ /dhcp4: false/ { d=1 }
  s=="eth0" && $0 ~ /dhcp4: true/ { bad=1 }
  s=="uplink" && $0 ~ /dhcp4: true/ { u=1 }
  s=="uplink" && $0 ~ /route-metric: 50/ { m=1 }
  $0 ~ /via:/ { gw=1 }
  END { exit !(a && d && u && m && !bad && !gw) }
' || fail "netplan shape"
for glob in 'enx*' 'enp*u*' 'usb*' 'wwan*' 'wwx*' 'wwp*'; do
  printf '%s\n' "$np" | grep -F -q "name: \"$glob\"" || fail "uplink glob $glob"
done
if render_station_netplan "$mac" nm >/dev/null 2>"$tmp/rend-err"; then
  fail "bad renderer must fail"
fi

dns=$(render_station_dnsmasq)
printf '%s\n' "$dns" | grep -qx 'interface=eth0' || fail "dnsmasq iface"
printf '%s\n' "$dns" | grep -qx 'bind-dynamic' || fail "dnsmasq bind"
printf '%s\n' "$dns" | grep -qx 'dhcp-range=192.168.33.100,192.168.33.180,255.255.255.0,12h' || fail "dnsmasq range"
printf '%s\n' "$dns" | grep -qx 'dhcp-option=option:router,192.168.33.1' || fail "dnsmasq router"
printf '%s\n' "$dns" | grep -qx 'port=0' || fail "dnsmasq dns off"
printf '%s\n' "$dns" | grep -qx 'dhcp-hostsfile=/etc/dnsmasq.static' || fail "dnsmasq static hosts"

wg=$(render_wg_uplink_dropin)
printf '%s\n' "$wg" | grep -qx 'ExecStartPre=/usr/local/sbin/mediateca-wg-wait-uplink' || fail "wg exec"
if printf '%s\n' "$wg" | grep -q 'mediateca-wg-release'; then
  fail "wg drop-in must not tear down an existing tunnel"
fi
if printf '%s\n' "$wg" | grep -q '[%$]'; then
  fail "wg drop-in must not contain systemd expansions"
fi
printf '%s\n' "$wg" | grep -qx 'StartLimitIntervalSec=0' || fail "wg retries without limit"
printf '%s\n' "$wg" | grep -qx 'Restart=on-failure' || fail "wg restarts after a missed uplink"

wait_script=$(render_wg_uplink_wait)
printf '%s\n' "$wait_script" | sh -n || fail "wg wait syntax"
printf '%s\n' "$wait_script" > "$tmp/wg-wait"
chmod +x "$tmp/wg-wait"
mkdir -p "$tmp/bin"
cat > "$tmp/bin/ip" <<'EOF'
#!/bin/sh
printf '%s\n' "$FAKE_ROUTE"
EOF
chmod +x "$tmp/bin/ip"
FAKE_ROUTE='default via 10.0.0.1 dev enxaabbccddee metric 50' PATH="$tmp/bin:$PATH" MEDIATECA_WG_UPLINK_TRIES=1 "$tmp/wg-wait" || fail "usb route must pass"
if FAKE_ROUTE='default via 192.168.33.1 dev eth0 proto static' PATH="$tmp/bin:$PATH" MEDIATECA_WG_UPLINK_TRIES=1 "$tmp/wg-wait" >/dev/null 2>&1; then
  fail "eth0 route must not start wg"
fi
if FAKE_ROUTE='' PATH="$tmp/bin:$PATH" MEDIATECA_WG_UPLINK_TRIES=1 "$tmp/wg-wait" >/dev/null 2>&1; then
  fail "missing route must not start wg"
fi

apply=$(render_network_apply_script networkd "$mac")
printf '%s\n' "$apply" | sh -n || fail "apply script syntax"
printf '%s\n' "$apply" | grep -qx 'export LC_ALL=C.UTF-8' || fail "apply must pin locale"
printf '%s\n' "$apply" | grep -q 'renderer="networkd"' || fail "apply renderer"
printf '%s\n' "$apply" | grep -q "mac=\"$mac\"" || fail "apply mac"
printf '%s\n' "$apply" | grep -q '10.20.0.0/22' || fail "apply vpn subnet"
printf '%s\n' "$apply" | grep -q 'place_wg0_conf /etc/wireguard' || fail "apply must copy wg0.conf from voxel home"
printf '%s\n' "$apply" | grep -q 'ensure_wg0_from_config' || fail "apply must bring wg0 up from the installed config"
printf '%s\n' "$apply" | grep -q 'wg-quick@wg0 is not enabled for autostart' || fail "apply must verify wg autostart"
printf '%s\n' "$apply" | grep -q 'wg0 is not up' || fail "apply must verify the VPN client is up"
restart_at=$(printf '%s\n' "$apply" | grep -n 'systemctl restart wg-quick@wg0' | head -n 1 | cut -d: -f1)
enable_at=$(printf '%s\n' "$apply" | grep -n 'systemctl enable wg-quick@wg0' | head -n 1 | cut -d: -f1)
[ -n "$restart_at" ] && [ -n "$enable_at" ] || fail "wg start and enable"
[ "$enable_at" -lt "$restart_at" ] || fail "wg enable must happen even when start is skipped"
printf '%s\n' "$apply" | grep -q 'ip link show wg0' || fail "wg must notice an existing tunnel"
printf '%s\n' "$apply" | grep -q 'leaving the tunnel in place' || fail "wg must keep an existing tunnel"
printf '%s\n' "$apply" | grep -q 'systemctl is-active --quiet wg-quick@wg0' || fail "wg must not stop an active tunnel"
if printf '%s\n' "$apply" | grep -q 'wg-quick down'; then
  fail "apply must not bring wg0 down"
fi
printf '%s\n' "$apply" | grep -q 'systemctl restart dnsmasq' || fail "apply dnsmasq"
printf '%s\n' "$apply" | grep -q 'chown mediateca:mediateca /etc/dnsmasq.static' || fail "apply static file"
printf '%s\n' "$apply" | grep -q 'systemctl enable --now mediateca-dnsmasq-reload.path' || fail "apply static reload"
if printf '%s\n' "$apply" | grep -q '@@'; then
  fail "apply placeholder left behind"
fi

payload=$(render_network_payload "$mac" NetworkManager)
printf '%s\n' "$payload" | sh -n || fail "payload syntax"
printf '%s\n' "$payload" | grep -q '90-mediateca-station.yaml' || fail "payload netplan"
printf '%s\n' "$payload" | grep -q '70-mediateca-nics.rules' || fail "payload udev"
printf '%s\n' "$payload" | grep -q 'renderer: NetworkManager' || fail "payload renderer"
printf '%s\n' "$payload" | grep -q "ATTR{address}==\"$mac\"" || fail "payload mac"
printf '%s\n' "$payload" | grep -q '/usr/local/sbin/mediateca-wg-wait-uplink 0755' || fail "payload wg wait"
if printf '%s\n' "$payload" | grep -q 'mediateca-wg-release'; then
  fail "payload must not install wg release"
fi

mode_script=$(render_apply_mode_script "$mac")
printf '%s\n' "$mode_script" | sh -n || fail "mode script syntax"
printf '%s\n' "$mode_script" | grep -q "mac=\"$mac\"" || fail "mode mac"

got=$(printf '%s\n' 'aa:bb:cc:dd:ee:10	pci	0	pci-0000:02:00.0' | select_onboard_mac)
[ "$got" = "aa:bb:cc:dd:ee:10" ] || fail "single pci: $got"
got=$(printf '%s\n' 'aa:bb:cc:dd:ee:20	pci	0	pci-0000:02:00.0' 'aa:bb:cc:dd:ee:10	pci	1	pci-0000:03:00.0' | select_onboard_mac)
[ "$got" = "aa:bb:cc:dd:ee:10" ] || fail "onboard flag: $got"
got=$(printf '%s\n' 'aa:bb:cc:dd:ee:20	pci	0	pci-0000:02:00.0' 'aa:bb:cc:dd:ee:10	pci	0	pci-0000:01:00.0' | select_onboard_mac 2>"$tmp/multi")
[ "$got" = "aa:bb:cc:dd:ee:10" ] || fail "lowest path: $got"
grep -q 'multiple PCI ethernet' "$tmp/multi" || fail "multiple pci warning"
if printf '%s\n' 'aa:bb:cc:dd:ee:30	usb	0	usb-1-2' | select_onboard_mac >/dev/null 2>"$tmp/usb-err"; then
  fail "usb nic must not be the RJ45"
fi
grep -q 'onboard RJ45 not found' "$tmp/usb-err" || fail "usb error text"
got=$(printf '%s\n' 'AA:BB:CC:DD:EE:11	pci	0	pci-0000:01:00.0' 'aa:bb:cc:dd:ee:30	usb	1	usb-1-1' | select_onboard_mac)
[ "$got" = "aa:bb:cc:dd:ee:11" ] || fail "normalize and ignore usb: $got"

got=$(printf '%s\n' 'aa:bb:cc:dd:ee:01	pci	0	pci-0000:01:00.0' | sh -c "$(detect_onboard_mac_script)" -- --select)
[ "$got" = "aa:bb:cc:dd:ee:01" ] || fail "detect script select: $got"

wg_home="$tmp/voxel-home"
wg_dest="$tmp/wireguard"
mkdir -p "$wg_home/vpn" "$wg_home/.hidden" "$wg_dest"
cat > "$tmp/wg-valid.conf" <<'EOF'
[Interface]
PrivateKey = AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAEE=
Address = 10.20.0.10/22

[Peer]
PublicKey = BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBEE=
AllowedIPs = 10.20.0.0/22
Endpoint = 10.20.0.1:51820
EOF
printf '%s\n' 'server {' '  listen 80;' '}' > "$tmp/nginx.conf"
is_wireguard_conf "$tmp/wg-valid.conf" || fail "valid wg conf rejected"
if is_wireguard_conf "$tmp/nginx.conf"; then
  fail "non-wireguard conf accepted"
fi
if is_wireguard_conf "$tmp/missing.conf"; then
  fail "missing conf accepted"
fi

cp "$tmp/wg-valid.conf" "$wg_home/site.conf"
cp "$tmp/nginx.conf" "$wg_home/notes.conf"
got=$(find_voxel_wireguard_conf "$wg_home") || fail "fallback conf not found"
[ "$got" = "$wg_home/site.conf" ] || fail "fallback conf: $got"

cp "$tmp/wg-valid.conf" "$wg_home/vpn/wg0.conf"
got=$(find_voxel_wireguard_conf "$wg_home") || fail "nested wg0.conf not found"
[ "$got" = "$wg_home/vpn/wg0.conf" ] || fail "nested wg0.conf: $got"

cp "$tmp/wg-valid.conf" "$wg_home/wg0.conf"
got=$(find_voxel_wireguard_conf "$wg_home") || fail "home wg0.conf not found"
[ "$got" = "$wg_home/wg0.conf" ] || fail "home wg0.conf: $got"

cp "$tmp/wg-valid.conf" "$wg_home/.hidden/wg0.conf"
rm -f "$wg_home/wg0.conf" "$wg_home/vpn/wg0.conf" "$wg_home/site.conf"
if find_voxel_wireguard_conf "$wg_home" >/dev/null; then
  fail "hidden or invalid conf must not be selected"
fi

cp "$tmp/wg-valid.conf" "$wg_home/office.conf"
got=$(place_wg0_conf "$wg_dest" "$wg_home") || fail "place wg0.conf"
[ "$got" = "$wg_dest/wg0.conf" ] || fail "placed path: $got"
[ -f "$wg_dest/wg0.conf" ] || fail "wg0.conf was not copied"
cmp -s "$wg_home/office.conf" "$wg_dest/wg0.conf" || fail "copied conf differs"
mode=$(stat -c %a "$wg_dest/wg0.conf")
[ "$mode" = 600 ] || fail "wg0.conf mode $mode"
printf '%s\n' 'keep-me' > "$wg_dest/wg0.conf"
place_wg0_conf "$wg_dest" "$wg_home" >/dev/null || fail "existing dest must be kept"
grep -qx 'keep-me' "$wg_dest/wg0.conf" || fail "existing wg0.conf was overwritten"

[ "$(apk_copy_action 0 1)" = skip ] || fail "existing apk is skipped"
[ "$(apk_copy_action 0 0)" = copy ] || fail "missing apk is copied"
[ "$(apk_copy_action 1 1)" = copy ] || fail "force copies existing apk"
[ "$(apk_skip_message 192.168.1.204)" = "192.168.1.204: /home/voxel/apk/voxel-mediastream.apk уже есть, копирование пропускается" ] || fail "skip message"

[ "$DEFAULT_PLAYER_UPDATE" = /home/voxel/apk/player_update ] || fail "player_update remote path"
fake_root=$(mktemp -d)
mkdir -p "$fake_root/deploy"
if require_repo_player_update "$fake_root" >/dev/null 2>"$tmp/upd-err"; then
  fail "require_repo_player_update must fail without deploy/player_update"
fi
grep -q 'deploy/player_update' "$tmp/upd-err" || fail "missing player_update error text"
printf '%s\n' '#!/bin/sh' >"$fake_root/deploy/player_update"
got_upd=$(require_repo_player_update "$fake_root") || fail "require_repo_player_update with file"
[ "$got_upd" = "$fake_root/deploy/player_update" ] || fail "player_update path: $got_upd"
rm -rf "$fake_root"
got_upd=$(require_repo_player_update "$(pwd)") || fail "repo player_update"
[ "$got_upd" = "$(pwd)/deploy/player_update" ] || fail "repo player_update path: $got_upd"
grep -q 'DEFAULT_PLAYER_UPDATE=/home/voxel/apk/player_update' ./deploy/install-stations.sh || fail "install must place player_update in ~/apk"
grep -q 'require_repo_player_update' ./deploy/install-stations.sh || fail "install must require repo player_update"
grep -q 'install -m 0755 .*player_update' ./deploy/install-stations.sh || fail "install must copy player_update as executable"

parse_install_args -f "$tmp/inv"
[ "$force_apk" = 1 ] || fail "force flag"
[ "$inv" = "$tmp/inv" ] || fail "inventory after -f"
parse_install_args "$tmp/inv" -f
[ "$force_apk" = 1 ] || fail "force flag after inventory"
[ "$inv" = "$tmp/inv" ] || fail "inventory before -f"
parse_install_args "$tmp/inv"
[ "$force_apk" = 0 ] || fail "force defaults off"
set +e
parse_install_args >/dev/null 2>"$tmp/usage"
rc=$?
set -e
[ "$rc" = 2 ] || fail "usage status $rc"
grep -q '\[-f\]' "$tmp/usage" || fail "usage text"
set +e
parse_install_args -x "$tmp/inv" >/dev/null 2>"$tmp/usage2"
rc=$?
set -e
[ "$rc" = 2 ] || fail "unknown flag status $rc"

echo "ok"
