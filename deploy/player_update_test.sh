#!/bin/sh
set -eu
cd "$(dirname "$0")/.."

fail() { echo "FAIL: $*" >&2; exit 1; }

script=./deploy/player_update
[ -f "$script" ] || fail "missing $script"
sh -n "$script" || fail "player_update syntax"

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

apk="$tmp/voxel-mediastream.apk"
printf 'apk' >"$apk"
leases="$tmp/leases"
neigh="$tmp/neigh"
static="$tmp/static"
state="$tmp/state"
log="$tmp/adb.log"
mkdir -p "$tmp/bin" "$state"

cat >"$tmp/bin/adb" <<'EOF'
#!/bin/sh
set -eu
log=${FAKE_ADB_LOG:?}
state=${FAKE_ADB_STATE:?}
printf '%s\n' "$*" >>"$log"

serial_ip() {
	printf '%s\n' "$1" | sed 's/:5555$//'
}

devdir() {
	ip=$(serial_ip "$1")
	printf '%s\n' "$state/$ip"
}

cmd=$1
shift
case $cmd in
connect)
	ip=$(serial_ip "$1")
	if [ -f "$state/$ip/offline" ]; then
		echo "failed to connect to $1"
		exit 0
	fi
	echo "connected to $1"
	;;
devices)
	echo "List of devices attached"
	if [ -f "$state/adb-devices" ]; then
		cat "$state/adb-devices"
	fi
	;;
-s)
	serial=$1
	shift
	dir=$(devdir "$serial")
	[ -d "$dir" ] || { echo "device not found" >&2; exit 1; }
	sub=$1
	shift
	case $sub in
	get-state)
		if [ -f "$dir/offline" ]; then
			echo offline
			exit 1
		fi
		echo device
		;;
	install)
		apk_path=$1
		[ "$apk_path" = "-r" ] && apk_path=$2
		[ -f "$apk_path" ] || { echo "apk missing" >&2; exit 1; }
		if [ -f "$dir/incompatible" ] && [ -f "$dir/installed" ]; then
			echo "Failure [INSTALL_FAILED_UPDATE_INCOMPATIBLE: Existing package com.voxel.mediastream signatures do not match newer version; ignoring!]"
			exit 1
		fi
		: >"$dir/installed"
		echo "1.1.11" >"$dir/version"
		echo Success
		;;
	uninstall)
		rm -f "$dir/installed" "$dir/incompatible" "$dir/version"
		echo Success
		;;
	shell)
		shellcmd=$1
		shift
		case $shellcmd in
		getprop)
			cat "$dir/characteristics"
			;;
		pm)
			if [ -f "$dir/installed" ]; then
				echo "package:/data/app/com.voxel.mediastream/base.apk"
			else
				exit 1
			fi
			;;
		am)
			: >"$dir/launched"
			echo "Starting: Intent"
			;;
		*)
			echo "unexpected shell $shellcmd" >&2
			exit 1
			;;
		esac
		;;
	*)
		echo "unexpected adb $sub" >&2
		exit 1
		;;
	esac
	;;
*)
	echo "unexpected adb $cmd" >&2
	exit 1
	;;
esac
EOF

cat >"$tmp/bin/curl" <<'EOF'
#!/bin/sh
set -eu
state=${FAKE_ADB_STATE:?}
url=""
for arg in "$@"; do
	case $arg in
	http://*) url=$arg ;;
	esac
done
[ -n "$url" ] || exit 1
ip=$(printf '%s\n' "$url" | sed -n 's#http://\([^:/]*\):8989/api/health#\1#p')
[ -n "$ip" ] || exit 1
dir="$state/$ip"
if [ ! -f "$dir/launched" ] && [ ! -f "$dir/health-up" ]; then
	exit 7
fi
if [ ! -f "$dir/version" ]; then
	exit 7
fi
ver=$(cat "$dir/version")
printf '{"app":"voxel-media-stream","version":"%s","ok":true}\n' "$ver"
EOF

chmod +x "$tmp/bin/adb" "$tmp/bin/curl"

setup_device() {
	ip=$1
	kind=$2
	mkdir -p "$state/$ip"
	printf '%s\n' "$kind" >"$state/$ip/characteristics"
}

run_update() {
	: >"$log"
	PATH="$tmp/bin:$PATH" \
		FAKE_ADB_LOG="$log" \
		FAKE_ADB_STATE="$state" \
		PLAYER_UPDATE_APK="$apk" \
		PLAYER_UPDATE_LEASES="$leases" \
		PLAYER_UPDATE_NEIGH="$neigh" \
		PLAYER_UPDATE_STATIC="$static" \
		PLAYER_UPDATE_SLEEP=0 \
		PLAYER_UPDATE_HEALTH_TRIES=2 \
		"$script"
}

# already current: skip install
setup_device 192.168.33.102 'tv,nosdcard'
: >"$state/192.168.33.102/installed"
echo 1.1.11 >"$state/192.168.33.102/version"
: >"$state/192.168.33.102/health-up"
printf '%s\n' '0 aa:bb:cc:dd:ee:01 192.168.33.102 tv *' >"$leases"
: >"$neigh"
: >"$static"
run_update >"$tmp/out" || fail "already current must succeed"
grep -q '192.168.33.102' "$tmp/out" || fail "must report current device"
if grep -q ' install ' "$log"; then
	fail "already current must not reinstall"
fi

# compatible upgrade: install -r, no uninstall
rm -rf "$state/192.168.33.102"
setup_device 192.168.33.102 'tv,nosdcard'
: >"$state/192.168.33.102/installed"
echo 1.0.0 >"$state/192.168.33.102/version"
: >"$state/192.168.33.102/health-up"
run_update >"$tmp/out" || fail "compatible upgrade must succeed"
grep -q 'install -r' "$log" || fail "compatible upgrade uses install -r"
if grep -q ' uninstall ' "$log"; then
	fail "compatible upgrade must not uninstall"
fi
grep -qx '1.1.11' "$state/192.168.33.102/version" || fail "compatible upgrade version"
[ -f "$state/192.168.33.102/launched" ] || fail "compatible upgrade must launch player"

# signature mismatch: uninstall then install
rm -rf "$state/192.168.33.102"
setup_device 192.168.33.102 'tv,nosdcard'
: >"$state/192.168.33.102/installed"
: >"$state/192.168.33.102/incompatible"
echo 1.0.0 >"$state/192.168.33.102/version"
: >"$state/192.168.33.102/health-up"
run_update >"$tmp/out" || fail "incompatible upgrade must succeed after uninstall"
grep -q 'uninstall com.voxel.mediastream' "$log" || fail "incompatible upgrade must uninstall"
grep -q 'install ' "$log" || fail "incompatible upgrade must install after uninstall"
grep -qx '1.1.11' "$state/192.168.33.102/version" || fail "incompatible upgrade version"

# skip router, update tv and mediabox from mixed discovery
rm -rf "$state"
mkdir -p "$state"
setup_device 192.168.33.102 'tv,nosdcard'
: >"$state/192.168.33.102/installed"
echo 1.0.0 >"$state/192.168.33.102/version"
: >"$state/192.168.33.102/health-up"
setup_device 192.168.33.114 'mbx,nosdcard'
: >"$state/192.168.33.114/installed"
echo 1.0.0 >"$state/192.168.33.114/version"
: >"$state/192.168.33.114/health-up"
setup_device 192.168.33.168 'router'
printf '%s\n' \
	'0 aa:bb:cc:dd:ee:01 192.168.33.102 tv *' \
	'0 aa:bb:cc:dd:ee:02 192.168.33.114 box *' \
	'0 aa:bb:cc:dd:ee:03 192.168.33.168 router *' >"$leases"
printf '%s\n' '192.168.33.114 lladdr 02:22:50:70:71:d8 REACHABLE' >"$neigh"
printf '%s\n' 'aa:bb:cc:dd:ee:01,192.168.33.102' >"$static"
run_update >"$tmp/out" || fail "mixed discovery must succeed"
grep -q '192.168.33.102' "$tmp/out" || fail "tv updated"
grep -q '192.168.33.114' "$tmp/out" || fail "mediabox updated"
if grep -q '192.168.33.168:5555 install' "$log"; then
	fail "router must not be updated"
fi
grep -qx '1.1.11' "$state/192.168.33.102/version" || fail "tv version"
grep -qx '1.1.11' "$state/192.168.33.114/version" || fail "box version"

# continue after one failure and exit 1
rm -rf "$state"
mkdir -p "$state"
setup_device 192.168.33.102 'tv,nosdcard'
: >"$state/192.168.33.102/offline"
setup_device 192.168.33.114 'mbx,nosdcard'
: >"$state/192.168.33.114/installed"
echo 1.0.0 >"$state/192.168.33.114/version"
: >"$state/192.168.33.114/health-up"
printf '%s\n' \
	'0 aa:bb:cc:dd:ee:01 192.168.33.102 tv *' \
	'0 aa:bb:cc:dd:ee:02 192.168.33.114 box *' >"$leases"
: >"$neigh"
: >"$static"
set +e
run_update >"$tmp/out" 2>"$tmp/err"
rc=$?
set -e
[ "$rc" = 1 ] || fail "partial failure status $rc"
grep -qx '1.1.11' "$state/192.168.33.114/version" || fail "must continue after one failure"

# missing apk
rm -f "$apk"
set +e
run_update >"$tmp/out" 2>"$tmp/err"
rc=$?
set -e
[ "$rc" = 2 ] || fail "missing apk status $rc"
grep -q 'voxel-mediastream.apk' "$tmp/err" || fail "missing apk message"

echo "ok"
