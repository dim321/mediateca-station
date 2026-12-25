#!/bin/sh
set -eu

# HUB_HOSTNAME=broadcast.mediateca.store
# HUB_HOSTS_IP=192.168.100.250
# HUB_BASE_URL=https://broadcast.mediateca.store
HUB_HOSTNAME=mediamodus.ru
# HUB_HOSTS_IP=95.170.176.130
HUB_HOSTS_IP=10.20.0.1
HUB_BASE_URL=https://mediamodus.ru
SSH_USER=voxel
# SSH_PORT=5956
SSH_PORT=22
TAB=$(printf '\t')
DEFAULT_VOXEL_APK=/home/voxel/apk/voxel-mediastream.apk
DEFAULT_PLAYER_UPDATE=/home/voxel/apk/player_update
REPO_VOXEL_APK_REL=deploy/voxel-release-1.1.11.apk
REPO_PLAYER_UPDATE_REL=deploy/player_update

validate_token() {
	token=$1
	[ -n "$token" ] || return 1
	case $token in
	*[!0123456789abcdefABCDEF]*) return 1 ;;
	esac
}

parse_inventory() {
	path=$1
	ips=""
	while IFS= read -r line || [ -n "$line" ]; do
		case $line in
		'' | '#'*) continue ;;
		esac
		case $line in
		*"$TAB"*) ;;
		*)
			echo "invalid inventory line (expected IP and token separated by tab)" >&2
			return 1
			;;
		esac
		ip=${line%%"$TAB"*}
		token=${line#*"$TAB"}
		if ! validate_token "$token"; then
			echo "invalid token for IP $ip" >&2
			return 1
		fi
		case " $ips " in
		*" $ip "*)
			echo "duplicate IP: $ip" >&2
			return 1
			;;
		esac
		ips="$ips $ip"
		printf '%s\t%s\n' "$ip" "$token"
	done <"$path"
}

render_config() {
	token=$1
	if ! validate_token "$token"; then
		echo "invalid token" >&2
		return 1
	fi
	cat <<EOF
hub_base_url: "$HUB_BASE_URL"
agent_token: "$token"
late_threshold: "2s"
poll_interval: "1m"
data_dir: "/var/lib/mediateca-station"
broadcast_bind: "192.168.33.1"
stream_backend: "builtin"
fifo_dir: "/var/lib/mediateca-station/fifo"
voxel_apk: "$DEFAULT_VOXEL_APK"
chunk_size: 18800
feeder_pace: "realtime"
stream_buffer_ms: 1500
air_buffer_ms: 1500
EOF
}

render_hosts_file() {
	while IFS= read -r line || [ -n "$line" ]; do
		[ -z "$line" ] && continue
		set -- $line
		[ "$2" = "$HUB_HOSTNAME" ] && continue
		printf '%s\n' "$line"
	done
	printf '%s %s\n' "$HUB_HOSTS_IP" "$HUB_HOSTNAME"
}

render_unit() {
	cat <<'EOF'
[Unit]
Description=Mediateca station
After=network-online.target
Wants=network-online.target

[Service]
ExecStart=/usr/local/bin/mediateca-station -config /etc/mediateca-station/config.yaml
Restart=always
RestartSec=2
User=mediateca
SupplementaryGroups=dnsmasq-leases
NoNewPrivileges=true

[Install]
WantedBy=multi-user.target
EOF
}

normalize_mac() {
	local mac
	mac=$(printf '%s\n' "${1:-}" | tr '[:upper:]' '[:lower:]' | tr -d '[:space:]')
	case $mac in
	[0-9a-f][0-9a-f]:[0-9a-f][0-9a-f]:[0-9a-f][0-9a-f]:[0-9a-f][0-9a-f]:[0-9a-f][0-9a-f]:[0-9a-f][0-9a-f])
		printf '%s\n' "$mac"
		;;
	*)
		echo "invalid MAC" >&2
		return 1
		;;
	esac
}

# stdin rows: mac<TAB>bus<TAB>onboard<TAB>path
# bus is pci or usb. onboard is 1 when udev marks the NIC onboard.
# Prints the RJ45 MAC. USB devices are never selected.
select_onboard_mac() {
	local best best_path onboard_mac onboard_count pci_count tab mac bus onboard path extra
	best=""
	best_path=""
	onboard_mac=""
	onboard_count=0
	pci_count=0
	tab=$(printf '\t')
	while IFS=$tab read -r mac bus onboard path extra; do
		[ -n "$mac" ] || continue
		[ "$bus" = "pci" ] || continue
		mac=$(normalize_mac "$mac") || continue
		pci_count=$((pci_count + 1))
		if [ "$onboard" = "1" ]; then
			onboard_count=$((onboard_count + 1))
			onboard_mac=$mac
		fi
		if [ -z "$best" ] || [ "$path" \< "$best_path" ]; then
			best=$mac
			best_path=$path
		fi
	done
	if [ "$onboard_count" -eq 1 ]; then
		printf '%s\n' "$onboard_mac"
		return 0
	fi
	if [ "$pci_count" -eq 1 ]; then
		printf '%s\n' "$best"
		return 0
	fi
	if [ "$pci_count" -gt 1 ]; then
		echo "multiple PCI ethernet devices; using $best ($best_path)" >&2
		printf '%s\n' "$best"
		return 0
	fi
	echo "onboard RJ45 not found" >&2
	return 1
}

this_install_script() {
	local dir
	case $0 in
	*install-stations.sh)
		printf '%s\n' "$0"
		return
		;;
	esac
	dir=$(CDPATH= cd -- "$(dirname "$0")" && pwd)
	printf '%s\n' "$dir/install-stations.sh"
}

extract_function() {
	local name file
	name=$1
	file=$(this_install_script)
	awk -v fn="$name" '
		$0 == fn "() {" { p = 1 }
		p { print }
		p && $0 == "}" { exit }
	' "$file"
}

voxel_home_dir() {
	local home
	home=$(getent passwd voxel 2>/dev/null | cut -d: -f6)
	if [ -n "$home" ] && [ -d "$home" ]; then
		printf '%s\n' "$home"
		return 0
	fi
	if [ -d /home/voxel ]; then
		printf '%s\n' /home/voxel
		return 0
	fi
	echo "voxel home directory not found" >&2
	return 1
}

is_wireguard_conf() {
	local file
	file=$1
	[ -f "$file" ] || return 1
	[ -s "$file" ] || return 1
	grep -Eq '^[[:space:]]*\[Interface\][[:space:]]*(#.*)?$' "$file" || return 1
	grep -Eq '^[[:space:]]*PrivateKey[[:space:]]*=' "$file" || return 1
	grep -Eq '^[[:space:]]*\[Peer\][[:space:]]*(#.*)?$' "$file" || return 1
	grep -Eq '^[[:space:]]*PublicKey[[:space:]]*=' "$file" || return 1
}

# Prints a WireGuard config from the voxel home directory.
# Prefers wg0.conf, including a nested copy, then any other valid *.conf.
find_voxel_wireguard_conf() {
	local home file
	home=$1
	[ -d "$home" ] || return 1

	if [ -f "$home/wg0.conf" ]; then
		if is_wireguard_conf "$home/wg0.conf"; then
			printf '%s\n' "$home/wg0.conf"
			return 0
		fi
		echo "warn: $home/wg0.conf is not a WireGuard config" >&2
	fi

	while IFS= read -r file; do
		[ -n "$file" ] || continue
		[ "$file" = "$home/wg0.conf" ] && continue
		if is_wireguard_conf "$file"; then
			printf '%s\n' "$file"
			return 0
		fi
	done <<EOF
$(find "$home" \( -type d -name '.*' -prune \) -o \( -type f -name 'wg0.conf' -print \) 2>/dev/null | sort)
EOF

	while IFS= read -r file; do
		[ -n "$file" ] || continue
		[ "${file##*/}" = wg0.conf ] && continue
		if is_wireguard_conf "$file"; then
			printf '%s\n' "$file"
			return 0
		fi
	done <<EOF
$(find "$home" \( -type d -name '.*' -prune \) -o \( -type f -name '*.conf' -print \) 2>/dev/null | sort)
EOF

	return 1
}

place_wg0_conf() {
	local dest_dir home src dest
	dest_dir=$1
	home=$2
	dest=$dest_dir/wg0.conf
	if [ -f "$dest" ]; then
		printf '%s\n' "$dest"
		return 0
	fi
	src=$(find_voxel_wireguard_conf "$home") || return 1
	install -d -m 0700 "$dest_dir"
	install -m 0600 "$src" "$dest"
	chown root:root "$dest" 2>/dev/null || true
	echo "copied WireGuard config to $dest" >&2
	printf '%s\n' "$dest"
}

ensure_wg0_from_config() {
	local home
	if [ ! -f /etc/wireguard/wg0.conf ]; then
		home=$(voxel_home_dir) || home=
		if [ -n "$home" ]; then
			place_wg0_conf /etc/wireguard "$home" >/dev/null || true
		fi
	fi
	if [ ! -f /etc/wireguard/wg0.conf ]; then
		echo "note: place /etc/wireguard/wg0.conf (AllowedIPs 10.20.0.0/22) so the client comes up via the USB uplink" >&2
		return 0
	fi
	systemctl enable wg-quick@wg0 || echo "warn: could not enable wg-quick@wg0" >&2
	if ip link show wg0 >/dev/null 2>&1; then
		echo "note: wg0 is already up; leaving the tunnel in place" >&2
	else
		systemctl restart wg-quick@wg0 || echo "warn: wg-quick@wg0 did not start" >&2
	fi
	if ! systemctl is-enabled --quiet wg-quick@wg0; then
		echo "wg-quick@wg0 is not enabled for autostart" >&2
		return 1
	fi
	if ! ip link show wg0 >/dev/null 2>&1; then
		echo "wg0 is not up" >&2
		return 1
	fi
	if command -v wg >/dev/null 2>&1 && ! wg show wg0 >/dev/null 2>&1; then
		echo "wg0 is up but is not a WireGuard interface" >&2
		return 1
	fi
	echo "ok: wg0 is up with /etc/wireguard/wg0.conf; wg-quick@wg0 autostart is enabled"
}

emit_wg_conf_functions() {
	extract_function is_wireguard_conf
	echo
	extract_function voxel_home_dir
	echo
	extract_function find_voxel_wireguard_conf
	echo
	extract_function place_wg0_conf
	echo
	extract_function ensure_wg0_from_config
	echo
}

detect_onboard_mac_script() {
	echo 'set -eu'
	extract_function normalize_mac
	echo
	extract_function select_onboard_mac
	echo
	cat <<'EOF'
if [ "${1:-}" = "--select" ]; then
	select_onboard_mac
	exit
fi

rows=$(mktemp)
trap 'rm -f "$rows"' EXIT
for n in /sys/class/net/*; do
	[ -e "$n" ] || continue
	iface=${n##*/}
	[ "$iface" = "lo" ] && continue
	[ -d "$n/wireless" ] && continue
	[ -e "$n/phy80211" ] && continue
	type=$(cat "$n/type" 2>/dev/null || true)
	[ "$type" = "1" ] || continue
	case $iface in
	docker*|veth*|br-*|virbr*|wg*|tun*|tap*|tailscale*) continue ;;
	esac
	raw_mac=$(cat "$n/address" 2>/dev/null || true)
	[ -n "$raw_mac" ] || continue
	props=$(udevadm info -q property -p "$n" 2>/dev/null || true)
	bus=$(printf '%s\n' "$props" | sed -n 's/^ID_BUS=//p' | head -n 1)
	path=$(printf '%s\n' "$props" | sed -n 's/^ID_PATH=//p' | head -n 1)
	[ -n "$path" ] || path=$iface
	onboard=0
	if printf '%s\n' "$props" | grep -q '^ID_NET_NAME_ONBOARD='; then
		onboard=1
	fi
	if printf '%s\n' "$props" | grep -q '^DEVTYPE=wlan$'; then
		continue
	fi
	dev=$(readlink -f "$n/device" 2>/dev/null || true)
	case $dev in
	*"/usb"[0-9]*) continue ;;
	esac
	[ "$bus" = "pci" ] || continue
	printf '%s\t%s\t%s\t%s\n' "$raw_mac" "$bus" "$onboard" "$path" >>"$rows"
done
if ! mac=$(select_onboard_mac <"$rows"); then
	exit 1
fi
printf '%s\n' "$mac"
if systemctl is-active --quiet NetworkManager 2>/dev/null || systemctl is-enabled --quiet NetworkManager 2>/dev/null; then
	printf '%s\n' NetworkManager
else
	printf '%s\n' networkd
fi
EOF
}

render_station_udev() {
	local mac
	mac=$(normalize_mac "$1") || return 1
	cat <<EOF
# Onboard RJ45. The USB uplink is matched in netplan and is not renamed.
SUBSYSTEM=="net", ACTION=="add", SUBSYSTEMS=="pci", DRIVERS=="?*", ATTR{address}=="$mac", ATTR{type}=="1", NAME="eth0"
EOF
}

render_station_link() {
	local mac
	mac=$(normalize_mac "$1") || return 1
	cat <<EOF
[Match]
MACAddress=$mac
Type=ether

[Link]
Name=eth0
EOF
}

render_uplink_stanza() {
	local id glob
	id=$1
	glob=$2
	cat <<EOF
    $id:
      match:
        name: "$glob"
      dhcp4: true
      dhcp6: false
      optional: true
      dhcp4-overrides:
        route-metric: 50
EOF
}

render_station_netplan() {
	local mac renderer
	mac=$(normalize_mac "$1") || return 1
	renderer=$2
	case $renderer in
	networkd|NetworkManager) ;;
	*)
		echo "unexpected netplan renderer" >&2
		return 1
		;;
	esac
	{
		cat <<EOF
network:
  version: 2
  renderer: $renderer
  ethernets:
    # Onboard RJ45, television LAN. No default route: the USB uplink owns it.
    eth0:
      match:
        macaddress: "$mac"
      set-name: eth0
      dhcp4: false
      dhcp6: false
      addresses:
        - 192.168.33.1/24
      optional: true
EOF
		# Any USB port. Predictable names change with the port (enp*u*),
		# MAC names (enx*, wwx*) and modem names (wwan*, usb*, wwp*) do not
		# pin a connector. DHCP here is the underlay for WireGuard 10.20.0.0/22.
		render_uplink_stanza uplink_enx 'enx*'
		render_uplink_stanza uplink_enp 'enp*u*'
		render_uplink_stanza uplink_usb 'usb*'
		render_uplink_stanza uplink_wwan 'wwan*'
		render_uplink_stanza uplink_wwx 'wwx*'
		render_uplink_stanza uplink_wwp 'wwp*'
	}
}

render_station_dnsmasq() {
	cat <<'EOF'
# DHCP for Android TV on the onboard RJ45. DNS stays off.
port=0
bind-dynamic
interface=eth0
dhcp-authoritative
dhcp-range=192.168.33.100,192.168.33.180,255.255.255.0,12h
dhcp-option=option:router,192.168.33.1
dhcp-leasefile=/var/lib/misc/dnsmasq.leases
# Android TV reservations. One line per host: mac,ip. Re-read on SIGHUP.
dhcp-hostsfile=/etc/dnsmasq.static
log-dhcp
EOF
}

render_dnsmasq_reload_service() {
	cat <<'EOF'
[Unit]
Description=Tell dnsmasq to reread Android TV reservations

[Service]
Type=oneshot
ExecStart=/bin/systemctl kill -s HUP dnsmasq.service
EOF
}

render_dnsmasq_reload_path() {
	cat <<'EOF'
[Unit]
Description=Reload dnsmasq when Android TV reservations change

[Path]
PathChanged=/etc/dnsmasq.static
Unit=mediateca-dnsmasq-reload.service

[Install]
WantedBy=multi-user.target
EOF
}

render_dnsmasq_lease_dropin() {
	cat <<'EOF'
[Service]
ExecStartPost=/bin/sh -c 'if [ -f /var/lib/misc/dnsmasq.leases ]; then chgrp dnsmasq-leases /var/lib/misc/dnsmasq.leases; chmod 640 /var/lib/misc/dnsmasq.leases; fi'
EOF
}

render_wg_uplink_wait() {
	cat <<'EOF'
#!/bin/sh
# Default route must leave via the USB uplink. systemd would expand $ and %
# inside ExecStartPre, so this check lives in its own file.
tries=${MEDIATECA_WG_UPLINK_TRIES:-60}
i=0
while [ "$i" -lt "$tries" ]; do
	line=$(ip -4 route show default | head -n 1)
	dev=
	case $line in
	*" dev "*)
		rest=${line#* dev }
		dev=${rest%% *}
		;;
	esac
	if [ -n "$dev" ] && [ "$dev" != eth0 ] && [ "$dev" != lo ]; then
		exit 0
	fi
	i=$((i + 1))
	sleep 1
done
echo "default route is not the USB uplink" >&2
exit 1
EOF
}

render_wg_uplink_dropin() {
	cat <<'EOF'
[Unit]
After=network-online.target
Wants=network-online.target
# USB DHCP or a modem can appear after the first minute. Keep retrying.
StartLimitIntervalSec=0

[Service]
Restart=on-failure
RestartSec=10
# Handshake to the hub VPN (10.20.0.0/22) must leave via the USB uplink, not eth0.
ExecStartPre=/usr/local/sbin/mediateca-wg-wait-uplink
EOF
}

render_network_apply_script() {
	local renderer mac
	renderer=$1
	mac=$(normalize_mac "$2") || return 1
	case $renderer in
	networkd|NetworkManager) ;;
	*)
		echo "unexpected netplan renderer" >&2
		return 1
		;;
	esac
	printf '%s\n' '#!/bin/sh'
	emit_wg_conf_functions
	sed -e "s/@@RENDERER@@/$renderer/g" -e "s/@@MAC@@/$mac/g" <<'EOF'
set -eu
# SSH forwards the operator locale (ru_RU.UTF-8). The image only has C.UTF-8,
# and perl in update-initramfs / update-rc.d warns on every LC_* category.
export LC_ALL=C.UTF-8
export LANG=C.UTF-8
renderer="@@RENDERER@@"
mac="@@MAC@@"

echo "==> mediateca network apply mac=$mac renderer=$renderer"

# Copy wg0.conf from the voxel home directory before touching the tunnel.
if [ ! -f /etc/wireguard/wg0.conf ]; then
	wg_home=$(voxel_home_dir) || wg_home=
	if [ -n "$wg_home" ]; then
		place_wg0_conf /etc/wireguard "$wg_home" >/dev/null || true
	fi
fi

# The install SSH session arrives through wg0. Drop a failed unit's restart
# job before it can tear the tunnel down and cut that session.
systemctl daemon-reload
if [ -f /etc/wireguard/wg0.conf ] && ip link show wg0 >/dev/null 2>&1; then
	if ! systemctl is-active --quiet wg-quick@wg0; then
		systemctl stop wg-quick@wg0 || true
		systemctl reset-failed wg-quick@wg0 || true
	fi
fi

if [ -d /etc/cloud/cloud.cfg.d ]; then
	printf '%s\n' 'network: {config: disabled}' > /etc/cloud/cloud.cfg.d/99-mediateca-disable-network.cfg
fi

if command -v update-initramfs >/dev/null 2>&1; then
	update-initramfs -u || echo "warn: update-initramfs failed" >&2
fi

udevadm control --reload-rules
for n in /sys/class/net/*; do
	[ -e "$n/address" ] || continue
	addr=$(cat "$n/address" 2>/dev/null || true)
	if [ "$addr" = "$mac" ]; then
		udevadm trigger --action=add "$n" || true
	fi
done
udevadm settle || true

mkdir -p /etc/netplan/off
moved=""
for f in /etc/netplan/*.yaml; do
	[ -e "$f" ] || continue
	base=${f##*/}
	[ "$base" = "90-mediateca-station.yaml" ] && continue
	mv -f "$f" "/etc/netplan/off/$base"
	moved="$moved $base"
	echo "netplan: moved $base aside"
done

restore_netplan() {
	if [ -f /etc/netplan/90-mediateca-station.yaml ]; then
		mv -f /etc/netplan/90-mediateca-station.yaml /etc/netplan/off/90-mediateca-station.yaml
	fi
	for base in $moved; do
		if [ -f "/etc/netplan/off/$base" ]; then
			mv -f "/etc/netplan/off/$base" "/etc/netplan/$base"
		fi
	done
}

if ! netplan generate; then
	echo "netplan generate failed; restoring previous yaml" >&2
	restore_netplan
	exit 1
fi

	if [ "$renderer" = "networkd" ]; then
		if ! systemctl enable --now systemd-networkd; then
			echo "systemd-networkd failed; restoring previous yaml" >&2
			restore_netplan
			exit 1
		fi
	fi

if ! netplan apply; then
	echo "netplan apply failed; restoring previous yaml" >&2
	restore_netplan
	netplan apply || true
	exit 1
fi

install -d -m 0755 /var/lib/misc
if [ ! -f /var/lib/misc/dnsmasq.leases ]; then
	: > /var/lib/misc/dnsmasq.leases
fi
chgrp dnsmasq-leases /var/lib/misc/dnsmasq.leases 2>/dev/null || true
chmod 640 /var/lib/misc/dnsmasq.leases 2>/dev/null || true
if [ ! -f /etc/dnsmasq.static ]; then
	: > /etc/dnsmasq.static
fi
chown mediateca:mediateca /etc/dnsmasq.static
chmod 644 /etc/dnsmasq.static
systemctl daemon-reload
systemctl unmask dnsmasq
systemctl enable dnsmasq
systemctl restart dnsmasq
systemctl enable --now mediateca-dnsmasq-reload.path || echo "warn: dnsmasq static reload path not enabled" >&2

ensure_wg0_from_config

if systemctl is-enabled --quiet mediateca-station 2>/dev/null; then
	systemctl restart mediateca-station || echo "warn: mediateca-station did not restart" >&2
fi

echo "network applied: eth0 192.168.33.1, USB uplink DHCP"
EOF
}

render_apply_mode_script() {
	local mac
	mac=$(normalize_mac "$1") || return 1
	sed -e "s/@@MAC@@/$mac/g" <<'EOF'
set -eu
mac="@@MAC@@"
set -- ${SSH_CONNECTION:-}
if [ $# -lt 3 ]; then
	printf '%s\n' foreground
	exit 0
fi
server_ip=$3
iface=$(ip -4 -o addr show | awk -v ip="$server_ip" '{ split($4, a, "/"); if (a[1] == ip) { print $2; exit } }') || true
if [ -z "$iface" ]; then
	printf '%s\n' foreground
	exit 0
fi
cur=$(cat "/sys/class/net/$iface/address" 2>/dev/null || true)
if [ "$cur" = "$mac" ]; then
	printf '%s\n' background
else
	printf '%s\n' foreground
fi
EOF
}

emit_quoted_file() {
	local dest mode delim content
	dest=$1
	mode=$2
	delim=$3
	content=$4
	if printf '%s\n' "$content" | grep -qx "$delim"; then
		echo "delimiter collision: $delim" >&2
		return 1
	fi
	printf '%s\n' "write_file $dest $mode <<'$delim'"
	printf '%s\n' "$content"
	printf '%s\n' "$delim"
}

render_network_payload() {
	local mac renderer udev link np dns lease reloadSvc reloadPath wgWait wg apply
	mac=$(normalize_mac "$1") || return 1
	renderer=$2
	case $renderer in
	networkd|NetworkManager) ;;
	*)
		echo "unexpected netplan renderer" >&2
		return 1
		;;
	esac
	udev=$(render_station_udev "$mac")
	link=$(render_station_link "$mac")
	np=$(render_station_netplan "$mac" "$renderer")
	dns=$(render_station_dnsmasq)
	lease=$(render_dnsmasq_lease_dropin)
	reloadSvc=$(render_dnsmasq_reload_service)
	reloadPath=$(render_dnsmasq_reload_path)
	wgWait=$(render_wg_uplink_wait)
	wg=$(render_wg_uplink_dropin)
	apply=$(render_network_apply_script "$renderer" "$mac")
	cat <<'EOF'
#!/bin/sh
set -eu
export LC_ALL=C.UTF-8
export LANG=C.UTF-8
write_file() {
	dest=$1
	mode=$2
	tmp=$(mktemp)
	cat > "$tmp"
	install -m "$mode" "$tmp" "$dest"
	rm -f "$tmp"
}
mkdir -p /etc/udev/rules.d /etc/systemd/network /etc/netplan /etc/dnsmasq.d \
	/etc/systemd/system/dnsmasq.service.d /etc/systemd/system/wg-quick@wg0.service.d \
	/usr/local/sbin /var/lib/misc
if ! command -v netplan >/dev/null 2>&1; then
	export DEBIAN_FRONTEND=noninteractive
	apt-get update
	apt-get install -y netplan.io
fi
EOF
	emit_quoted_file /etc/udev/rules.d/70-mediateca-nics.rules 0644 MEDIATECA_END_UDEV "$udev"
	emit_quoted_file /etc/systemd/network/10-mediateca-eth0.link 0644 MEDIATECA_END_LINK "$link"
	emit_quoted_file /etc/netplan/90-mediateca-station.yaml 0600 MEDIATECA_END_NETPLAN "$np"
	emit_quoted_file /etc/dnsmasq.d/mediateca-tv.conf 0644 MEDIATECA_END_DNS "$dns"
	emit_quoted_file /etc/systemd/system/dnsmasq.service.d/mediateca-leases.conf 0644 MEDIATECA_END_LEASE "$lease"
	emit_quoted_file /etc/systemd/system/mediateca-dnsmasq-reload.service 0644 MEDIATECA_END_RELOAD "$reloadSvc"
	emit_quoted_file /etc/systemd/system/mediateca-dnsmasq-reload.path 0644 MEDIATECA_END_RELOAD_PATH "$reloadPath"
	emit_quoted_file /usr/local/sbin/mediateca-wg-wait-uplink 0755 MEDIATECA_END_WG_WAIT "$wgWait"
	emit_quoted_file /etc/systemd/system/wg-quick@wg0.service.d/uplink.conf 0644 MEDIATECA_END_WG "$wg"
	emit_quoted_file /usr/local/sbin/mediateca-apply-network 0755 MEDIATECA_END_APPLY "$apply"
	cat <<'EOF'
mode=${1:-foreground}
case $mode in
foreground|background) ;;
*)
	echo "bad apply mode" >&2
	exit 1
	;;
esac
if [ "$mode" = "background" ]; then
	echo "warn: SSH is on the onboard RJ45; network apply is mediateca-net-apply" >&2
	systemctl reset-failed mediateca-net-apply 2>/dev/null || true
	if ! systemd-run --collect --unit=mediateca-net-apply /usr/local/sbin/mediateca-apply-network; then
		nohup /usr/local/sbin/mediateca-apply-network >/var/log/mediateca-net-apply.log 2>&1 &
	fi
	exit 0
fi
/usr/local/sbin/mediateca-apply-network
EOF
}

# Remote setup script: packages + dirs. Does not adb-install to TVs (may be offline).
remote_setup_script() {
	emit_wg_conf_functions
	cat <<'EOF'
set -eu
export LC_ALL=C.UTF-8
export LANG=C.UTF-8

apt_install() {
	pkg=$1
	if command -v apt-get >/dev/null 2>&1; then
		export DEBIAN_FRONTEND=noninteractive
		apt-get install -y "$pkg"
		return
	fi
	echo "cannot install $pkg: no apt-get" >&2
	return 1
}

need_cmd() {
	cmd=$1
	pkg=$2
	if command -v "$cmd" >/dev/null 2>&1; then
		echo "ok: $cmd"
		return 0
	fi
	echo "installing $pkg (provides $cmd)"
	apt_install "$pkg"
	command -v "$cmd" >/dev/null 2>&1
}

echo "==> deps: systemctl"
if ! command -v systemctl >/dev/null 2>&1; then
	echo "systemctl not found; systemd is required" >&2
	exit 1
fi

echo "==> deps: adb"
need_cmd adb adb || need_cmd adb android-tools-adb || {
	echo "adb is required in PATH" >&2
	exit 1
}

echo "==> deps: wake-on-lan"
if command -v wakeonlan >/dev/null 2>&1 || command -v etherwake >/dev/null 2>&1; then
	echo "ok: wol utility present"
else
	apt_install wakeonlan 2>/dev/null || apt_install etherwake 2>/dev/null || true
	if command -v wakeonlan >/dev/null 2>&1 || command -v etherwake >/dev/null 2>&1; then
		echo "ok: wol utility installed"
	else
		echo "warn: neither wakeonlan nor etherwake available (WOL optional)" >&2
	fi
fi

echo "==> deps: dnsmasq"
if command -v dnsmasq >/dev/null 2>&1 || dpkg -s dnsmasq >/dev/null 2>&1; then
	echo "ok: dnsmasq package present"
else
	apt_install dnsmasq
fi

echo "==> deps: wireguard"
if command -v wg >/dev/null 2>&1; then
	echo "ok: wireguard"
else
	apt_install wireguard
fi

echo "==> wireguard config"
if [ -f /etc/wireguard/wg0.conf ]; then
	echo "ok: /etc/wireguard/wg0.conf"
else
	wg_home=$(voxel_home_dir) || wg_home=
	if [ -n "$wg_home" ] && place_wg0_conf /etc/wireguard "$wg_home" >/dev/null; then
		echo "ok: installed /etc/wireguard/wg0.conf from voxel home"
	else
		echo "note: /etc/wireguard/wg0.conf is missing and voxel home has no WireGuard config" >&2
	fi
fi
getent group dnsmasq-leases >/dev/null || groupadd --system dnsmasq-leases
if [ -f /var/lib/misc/dnsmasq.leases ]; then
	chgrp dnsmasq-leases /var/lib/misc/dnsmasq.leases 2>/dev/null || true
	chmod 640 /var/lib/misc/dnsmasq.leases 2>/dev/null || true
fi

echo "==> deps: NTP client"
if systemctl list-unit-files chrony.service chronyd.service systemd-timesyncd.service 2>/dev/null | grep -q enabled || \
	systemctl is-active --quiet chrony chronyd systemd-timesyncd 2>/dev/null || \
	command -v chronyd >/dev/null 2>&1 || command -v chronyc >/dev/null 2>&1; then
	echo "ok: NTP client present"
else
	if apt_install chrony; then
		systemctl enable --now chrony 2>/dev/null || systemctl enable --now chronyd 2>/dev/null || true
		echo "ok: chrony installed"
	else
		echo "warn: could not install chrony; ensure an NTP client is running" >&2
	fi
fi

echo "==> user and dirs"
if ! getent passwd mediateca >/dev/null; then
	useradd --system --create-home --home-dir /var/lib/mediateca-station mediateca
fi
usermod -a -G dnsmasq-leases mediateca 2>/dev/null || true
install -d -m 0700 -o mediateca -g mediateca /var/lib/mediateca-station
install -d -m 0700 -o mediateca -g mediateca /var/lib/mediateca-station/fifo
install -d -m 0750 -o root -g mediateca /etc/mediateca-station
# APK under voxel home; mediateca must traverse home and read the file (adb install).
install -d -m 0755 -o voxel -g voxel /home/voxel/apk
chmod o+x /home/voxel
EOF
}

require_repo_apk() {
	repo_root=$1
	apk_src=$repo_root/$REPO_VOXEL_APK_REL
	if [ ! -f "$apk_src" ]; then
		echo "missing $apk_src — commit Voxel APK as $REPO_VOXEL_APK_REL before install" >&2
		return 1
	fi
	printf '%s\n' "$apk_src"
}

ensure_repo_apk() {
	if [ -n "${repo_apk:-}" ]; then
		printf '%s\n' "$repo_apk"
		return 0
	fi
	repo_apk=$(require_repo_apk "$repo_root") || return 1
	printf '%s\n' "$repo_apk"
}

require_repo_player_update() {
	repo_root=$1
	upd_src=$repo_root/$REPO_PLAYER_UPDATE_REL
	if [ ! -f "$upd_src" ]; then
		echo "missing $upd_src — commit player update script as $REPO_PLAYER_UPDATE_REL before install" >&2
		return 1
	fi
	printf '%s\n' "$upd_src"
}

parse_install_args() {
	force_apk=0
	inv=
	while [ $# -gt 0 ]; do
		case $1 in
		-f)
			force_apk=1
			shift
			;;
		--)
			shift
			break
			;;
		-*)
			echo "usage: $0 [-f] <inventory.tsv>" >&2
			return 2
			;;
		*)
			if [ -n "$inv" ]; then
				echo "usage: $0 [-f] <inventory.tsv>" >&2
				return 2
			fi
			inv=$1
			shift
			;;
		esac
	done
	while [ $# -gt 0 ]; do
		if [ -n "$inv" ]; then
			echo "usage: $0 [-f] <inventory.tsv>" >&2
			return 2
		fi
		case $1 in
		-*)
			echo "usage: $0 [-f] <inventory.tsv>" >&2
			return 2
			;;
		esac
		inv=$1
		shift
	done
	if [ -z "$inv" ]; then
		echo "usage: $0 [-f] <inventory.tsv>" >&2
		return 2
	fi
	return 0
}

apk_copy_action() {
	local force exists
	force=$1
	exists=$2
	if [ "$force" = 1 ]; then
		printf '%s\n' copy
		return 0
	fi
	if [ "$exists" = 1 ]; then
		printf '%s\n' skip
		return 0
	fi
	printf '%s\n' copy
}

apk_skip_message() {
	local ip
	ip=$1
	printf '%s\n' "$ip: $DEFAULT_VOXEL_APK уже есть, копирование пропускается"
}

install_one() {
	ip=$1
	token=$2
	binpath=$3
	apk_src=$4
	apk_force=${5:-0}
	ssh_opts="-o BatchMode=yes -o Port=${SSH_PORT}"

	echo "==> $ip ($SSH_USER): setup"
	stage=setup
	if ! remote_setup_script | ssh $ssh_opts "${SSH_USER}@${ip}" sudo bash -s; then
		echo "failed $ip $stage" >&2
		return 1
	fi

	echo "==> $ip ($SSH_USER): binary"
	stage=binary
	if ! scp $ssh_opts "$binpath" "${SSH_USER}@${ip}:/tmp/mediateca-station.new"; then
		echo "failed $ip $stage" >&2
		return 1
	fi
	if ! ssh $ssh_opts "${SSH_USER}@${ip}" 'sudo install -m 0755 /tmp/mediateca-station.new /usr/local/bin/mediateca-station && rm -f /tmp/mediateca-station.new'; then
		echo "failed $ip $stage" >&2
		return 1
	fi

	echo "==> $ip ($SSH_USER): voxel apk"
	stage=apk
	apk_exists=0
	if [ "$apk_force" != 1 ]; then
		if ssh $ssh_opts "${SSH_USER}@${ip}" "sudo test -f $DEFAULT_VOXEL_APK"; then
			apk_exists=1
		else
			ssh_rc=$?
			if [ "$ssh_rc" -ne 1 ]; then
				echo "failed $ip $stage" >&2
				return 1
			fi
		fi
	fi
	if [ "$(apk_copy_action "$apk_force" "$apk_exists")" = skip ]; then
		apk_skip_message "$ip"
	else
		if [ -z "$apk_src" ]; then
			if ! apk_src=$(ensure_repo_apk); then
				echo "failed $ip $stage" >&2
				return 1
			fi
		fi
		if ! scp $ssh_opts "$apk_src" "${SSH_USER}@${ip}:/tmp/voxel-mediastream.apk.new"; then
			echo "failed $ip $stage" >&2
			return 1
		fi
		if ! ssh $ssh_opts "${SSH_USER}@${ip}" "sudo install -d -m 0755 -o voxel -g voxel /home/voxel/apk && sudo chmod o+x /home/voxel && sudo install -m 0644 -o voxel -g voxel /tmp/voxel-mediastream.apk.new $DEFAULT_VOXEL_APK && rm -f /tmp/voxel-mediastream.apk.new"; then
			echo "failed $ip $stage" >&2
			return 1
		fi
	fi

	echo "==> $ip ($SSH_USER): player_update"
	stage=player_update
	upd_src=$(require_repo_player_update "$repo_root") || {
		echo "failed $ip $stage" >&2
		return 1
	}
	if ! scp $ssh_opts "$upd_src" "${SSH_USER}@${ip}:/tmp/player_update.new"; then
		echo "failed $ip $stage" >&2
		return 1
	fi
	if ! ssh $ssh_opts "${SSH_USER}@${ip}" "sudo install -d -m 0755 -o voxel -g voxel /home/voxel/apk && sudo chmod o+x /home/voxel && sudo install -m 0755 -o voxel -g voxel /tmp/player_update.new $DEFAULT_PLAYER_UPDATE && rm -f /tmp/player_update.new"; then
		echo "failed $ip $stage" >&2
		return 1
	fi

	echo "==> $ip ($SSH_USER): config"
	stage=config
	local_config=$(umask 077; mktemp "${TMPDIR:-/tmp}/mediateca-config.XXXXXX")
	if ! render_config "$token" >"$local_config"; then
		rm -f "$local_config"
		echo "failed $ip $stage" >&2
		return 1
	fi
	if ! scp $ssh_opts "$local_config" "${SSH_USER}@${ip}:/tmp/config.yaml.new"; then
		rm -f "$local_config"
		echo "failed $ip $stage" >&2
		return 1
	fi
	rm -f "$local_config"
	if ! ssh $ssh_opts "${SSH_USER}@${ip}" 'sudo install -m 0600 -o mediateca -g mediateca /tmp/config.yaml.new /etc/mediateca-station/config.yaml && rm -f /tmp/config.yaml.new'; then
		echo "failed $ip $stage" >&2
		return 1
	fi

	echo "==> $ip ($SSH_USER): hosts"
	stage=hosts
	local_hosts=$(mktemp "${TMPDIR:-/tmp}/mediateca-hosts-in.XXXXXX")
	local_rendered=$(mktemp "${TMPDIR:-/tmp}/mediateca-hosts-out.XXXXXX")
	if ! ssh $ssh_opts "${SSH_USER}@${ip}" 'sudo cat /etc/hosts' >"$local_hosts"; then
		rm -f "$local_hosts" "$local_rendered"
		echo "failed $ip $stage" >&2
		return 1
	fi
	if ! render_hosts_file <"$local_hosts" >"$local_rendered"; then
		rm -f "$local_hosts" "$local_rendered"
		echo "failed $ip $stage" >&2
		return 1
	fi
	rm -f "$local_hosts"
	if ! scp $ssh_opts "$local_rendered" "${SSH_USER}@${ip}:/tmp/hosts.new"; then
		rm -f "$local_rendered"
		echo "failed $ip $stage" >&2
		return 1
	fi
	rm -f "$local_rendered"
	if ! ssh $ssh_opts "${SSH_USER}@${ip}" 'tmp=$(mktemp) && sudo cp /tmp/hosts.new "$tmp" && sudo mv "$tmp" /etc/hosts && rm -f /tmp/hosts.new'; then
		echo "failed $ip $stage" >&2
		return 1
	fi

	echo "==> $ip ($SSH_USER): unit"
	stage=unit
	if ! render_unit | ssh $ssh_opts "${SSH_USER}@${ip}" 'sudo tee /etc/systemd/system/mediateca-station.service >/dev/null'; then
		echo "failed $ip $stage" >&2
		return 1
	fi

	echo "==> $ip ($SSH_USER): systemd"
	stage=systemd
	if ! ssh $ssh_opts "${SSH_USER}@${ip}" 'sudo systemctl daemon-reload && sudo systemctl enable --now mediateca-station && sudo systemctl restart mediateca-station'; then
		echo "failed $ip $stage" >&2
		return 1
	fi

	echo "==> $ip ($SSH_USER): network"
	stage=network
	local netinfo mac renderer apply_mode payload
	if ! netinfo=$(detect_onboard_mac_script | ssh $ssh_opts "${SSH_USER}@${ip}" 'sudo bash -s'); then
		echo "failed $ip $stage" >&2
		return 1
	fi
	mac=$(printf '%s\n' "$netinfo" | sed -n '1p' | tr -d '[:space:]')
	renderer=$(printf '%s\n' "$netinfo" | sed -n '2p' | tr -d '[:space:]')
	if ! mac=$(normalize_mac "$mac"); then
		echo "failed $ip $stage" >&2
		return 1
	fi
	if ! apply_mode=$(render_apply_mode_script "$mac" | ssh $ssh_opts "${SSH_USER}@${ip}" 'bash -s'); then
		echo "failed $ip $stage" >&2
		return 1
	fi
	apply_mode=$(printf '%s\n' "$apply_mode" | tr -d '[:space:]')
	case $apply_mode in
	foreground|background) ;;
	*)
		echo "failed $ip $stage" >&2
		return 1
		;;
	esac
	payload=$(umask 077; mktemp "${TMPDIR:-/tmp}/mediateca-net.XXXXXX")
	if ! render_network_payload "$mac" "$renderer" >"$payload"; then
		rm -f "$payload"
		echo "failed $ip $stage" >&2
		return 1
	fi
	if ! ssh $ssh_opts "${SSH_USER}@${ip}" "sudo bash -s -- $apply_mode" <"$payload"; then
		rm -f "$payload"
		echo "failed $ip $stage" >&2
		return 1
	fi
	rm -f "$payload"

	echo "installed $ip"
}

main() {
	parse_install_args "$@" || exit $?
	if [ ! -f "$inv" ]; then
		echo "inventory file not found" >&2
		exit 1
	fi
	mode=$(stat -c %a "$inv")
	if [ "$mode" != "600" ]; then
		echo "inventory file must be mode 0600 (got $mode)" >&2
		exit 1
	fi

	stations=$(parse_inventory "$inv") || exit 1
	if [ -z "$stations" ]; then
		echo "no stations" >&2
		exit 1
	fi

	script_dir=$(CDPATH= cd -- "$(dirname "$0")" && pwd)
	repo_root=$(CDPATH= cd -- "$script_dir/.." && pwd)
	repo_apk=
	apk_src=
	if [ "$force_apk" = 1 ]; then
		apk_src=$(ensure_repo_apk) || exit 1
	fi
	require_repo_player_update "$repo_root" >/dev/null || exit 1
	tmpbin=$(mktemp "${TMPDIR:-/tmp}/mediateca-station.XXXXXX")
	trap 'rm -f "$tmpbin"' EXIT

	if ! (cd "$repo_root" && GOOS=linux GOARCH=amd64 go build -o "$tmpbin" ./cmd/station); then
		echo "build failed" >&2
		exit 1
	fi

	failed=0
	while IFS=$TAB read -r ip token; do
		if ! install_one "$ip" "$token" "$tmpbin" "$apk_src" "$force_apk"; then
			failed=1
		fi
	done <<EOF
$stations
EOF

	rm -f "$tmpbin"
	trap - EXIT
	exit "$failed"
}

if [ "${DEPLOY_STATIONS_LIB:-}" = 1 ]; then
	return 0 2>/dev/null || exit 0
fi

main "$@"
