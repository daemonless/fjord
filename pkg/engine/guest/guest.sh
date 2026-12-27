#!/bin/sh
# fjord guest helper: executed inside a persistent jail or container via
# `/bin/sh -s -- <subcommand> [args...]` with this script supplied on stdin.
# Wrapped in `main "$@" </dev/null` so child package managers and service
# scripts never consume script bytes from stdin or block on interactive prompts.

set -eu

is_freebsd_linuxulator() {
	if [ "${1:-0}" = "1" ]; then
		return 0
	fi
	if command -v uname >/dev/null 2>&1; then
		if [ "$(uname -s 2>/dev/null || :)" = "Linux" ] && uname -v 2>/dev/null | grep -qi 'freebsd'; then
			return 0
		fi
	fi
	return 1
}

ensure_container_pkg_quirks() {
	linuxulator=0
	if is_freebsd_linuxulator "${1:-0}"; then
		linuxulator=1
	fi

	# Prevent RPM from failing when base packages (filesystem, setup) touch
	# container-managed virtual or bind-mounted paths (/proc, /sys, /dev, /etc/hosts).
	if [ -d /usr/lib/rpm ] || [ -d /etc/rpm ]; then
		if [ ! -f /etc/rpm/macros.fjord-container ]; then
			mkdir -p /etc/rpm 2>/dev/null || :
			if [ -w /etc/rpm ]; then
				printf '%%_netsharedpath /dev:/proc:/sys:/etc/hosts:/etc/resolv.conf:/etc/hostname\n' \
					> /etc/rpm/macros.fjord-container
			fi
		fi
	fi

	if [ "$linuxulator" = "1" ]; then
		# FreeBSD Linuxulator on ZFS lacks Linux security.capability xattrs (EOPNOTSUPP).
		# Create /etc/dnf/dnf.conf when absent too so microdnf on minimal images honors nocaps.
		if command -v dnf >/dev/null 2>&1 || command -v microdnf >/dev/null 2>&1 || [ -d /etc/dnf ]; then
			mkdir -p /etc/dnf 2>/dev/null || :
			if [ ! -f /etc/dnf/dnf.conf ] && [ -w /etc/dnf ]; then
				printf '[main]\ntsflags=nocaps\n' > /etc/dnf/dnf.conf
				printf '[fjord] created /etc/dnf/dnf.conf with tsflags=nocaps (Linuxulator)\n'
			elif [ -f /etc/dnf/dnf.conf ] && ! grep -q 'nocaps' /etc/dnf/dnf.conf 2>/dev/null; then
				printf '\ntsflags=nocaps\n' >> /etc/dnf/dnf.conf
				printf '[fjord] configured /etc/dnf/dnf.conf with tsflags=nocaps (Linuxulator)\n'
			fi
		fi
		# FreeBSD Linuxulator lacks mremap(2); pre-size APT's dynamic mmap cache.
		if [ -d /etc/apt/apt.conf.d ] && [ ! -f /etc/apt/apt.conf.d/99-freebsd-linuxulator.conf ]; then
			printf 'APT::Cache-Start "251658240";\n' > /etc/apt/apt.conf.d/99-freebsd-linuxulator.conf
			printf '[fjord] configured /etc/apt/apt.conf.d/99-freebsd-linuxulator.conf (Linuxulator)\n'
		fi
		# FreeBSD Linuxulator lacks seccomp(2) for pacman's alpm download sandbox.
		if [ -f /etc/pacman.conf ] && ! grep -q '^DisableSandbox$' /etc/pacman.conf 2>/dev/null; then
			sed -i \
				-e 's/^DownloadUser/#DownloadUser/' \
				-e 's/^CheckSpace/#CheckSpace/' \
				-e 's/^DisableSandboxFilesystem/DisableSandbox/' \
				/etc/pacman.conf
			grep -q '^DisableSandbox$' /etc/pacman.conf || sed -i '/^\[options\]/a DisableSandbox' /etc/pacman.conf
			printf '[fjord] configured /etc/pacman.conf with DisableSandbox (Linuxulator)\n'
		fi
	fi
}

cmd_provision() {
	linuxulator=0
	if [ "${1:-}" = "--linuxulator" ]; then
		linuxulator=1
	fi
	ensure_container_pkg_quirks "$linuxulator"
}

cmd_pkg_list() {
	if command -v pkg >/dev/null 2>&1; then
		if pkg -N >/dev/null 2>&1; then
			out=$(pkg query '%a %n %v' 2>/dev/null | awk '$1 == 0 && $2 !~ /^FreeBSD-/ { print $2, $3 }' || :)
			if [ -x /sbin/rcd ]; then
				printf '%s\n' "$out" | awk '$1 != "dsu" && NF > 0'
			else
				printf '%s\n' "$out"
			fi
		fi
	elif command -v dpkg-query >/dev/null 2>&1; then
		if command -v apt-mark >/dev/null 2>&1; then
			manual=$(apt-mark showmanual 2>/dev/null || :)
			if [ -n "$manual" ]; then
				dpkg-query -W -f='${db:Status-Abbrev}\t${Package}\t${Version}\n' 2>/dev/null |
					FJORD_MANUAL="$manual" awk 'BEGIN { n=split(ENVIRON["FJORD_MANUAL"], a, "\n"); for (i=1;i<=n;i++) if (a[i]!="") keep[a[i]]=1 } $1 ~ /^ii/ && keep[$2] { print $2, $3 }' || :
				return 0
			fi
		fi
		dpkg-query -W -f='${db:Status-Abbrev}\t${Package}\t${Version}\n' 2>/dev/null |
			awk '$1 ~ /^ii/ { print $2, $3 }' || :
	elif command -v apk >/dev/null 2>&1; then
		if [ -r /etc/apk/world ]; then
			world=$(sed -E 's/[<>~=].*$//; s/@.*$//' /etc/apk/world 2>/dev/null || :)
			if [ -n "$world" ]; then
				apk info -v 2>/dev/null | sed -E 's/-([0-9][^-]*-r[0-9]+)$/ \1/' |
					FJORD_WORLD="$world" awk 'BEGIN { n=split(ENVIRON["FJORD_WORLD"], a, "\n"); for (i=1;i<=n;i++) if (a[i]!="") keep[a[i]]=1 } keep[$1] { print $1, $2 }' || :
				return 0
			fi
		fi
		apk info -v 2>/dev/null | sed -E 's/-([0-9][^-]*-r[0-9]+)$/ \1/' || :
	elif command -v rpm >/dev/null 2>&1; then
		if command -v dnf >/dev/null 2>&1; then
			user_pkgs=$(dnf repoquery --installed --userinstalled --qf '%{name} %{version}-%{release}\n' 2>/dev/null || :)
			if [ -n "$user_pkgs" ]; then
				printf '%s\n' "$user_pkgs" | awk '$1 != "gpg-pubkey" && NF >= 2'
				return 0
			fi
		fi
		rpm -qa --qf '%{NAME} %{VERSION}-%{RELEASE}\n' 2>/dev/null | awk '$1 != "gpg-pubkey"' || :
	elif command -v pacman >/dev/null 2>&1; then
		pacman -Qe 2>/dev/null || :
	elif command -v xbps-query >/dev/null 2>&1; then
		raw=$(xbps-query -m 2>/dev/null || :)
		if [ -n "$raw" ]; then
			printf '%s\n' "$raw" | sed -E 's/-([^-]+_[0-9]+)$/ \1/' || :
		else
			xbps-query -l 2>/dev/null | awk '/^ii / { print $2 }' | sed -E 's/-([^-]+_[0-9]+)$/ \1/' || :
		fi
	fi
}

cmd_pkg_install() {
	if [ "$#" -eq 0 ]; then
		return 0
	fi
	ensure_container_pkg_quirks 0
	if command -v pkg >/dev/null 2>&1; then
		printf '$ pkg install -y -- %s\n' "$*"
		env ASSUME_ALWAYS_YES=yes pkg install -y -- "$@"
	elif command -v apt-get >/dev/null 2>&1; then
		printf '$ apt-get update && apt-get install -y -- %s\n' "$*"
		export DEBIAN_FRONTEND=noninteractive
		apt-get update
		apt-get install -y \
			-o Dpkg::Options::=--force-confdef \
			-o Dpkg::Options::=--force-confold \
			-- "$@"
	elif command -v apk >/dev/null 2>&1; then
		printf '$ apk add --no-cache -- %s\n' "$*"
		apk add --no-cache -- "$@"
	elif command -v dnf >/dev/null 2>&1; then
		printf '$ dnf install -y -- %s\n' "$*"
		dnf install -y -- "$@"
	elif command -v microdnf >/dev/null 2>&1; then
		printf '$ microdnf install -y -- %s\n' "$*"
		microdnf install -y -- "$@"
	elif command -v pacman >/dev/null 2>&1; then
		printf '$ pacman -Syu --noconfirm -- %s\n' "$*"
		pacman -Syu --noconfirm -- "$@"
	elif command -v zypper >/dev/null 2>&1; then
		printf '$ zypper --non-interactive install -- %s\n' "$*"
		zypper --non-interactive install -- "$@"
	elif command -v xbps-install >/dev/null 2>&1; then
		printf '$ xbps-install -Sy -- %s\n' "$*"
		xbps-install -Sy -- "$@"
	else
		printf '[error] No supported package manager found in guest.\n' >&2
		exit 127
	fi
}

cmd_pkg_remove() {
	target="${1:-}"
	if [ -z "$target" ]; then
		printf '[error] package name is required\n' >&2
		exit 2
	fi
	case "$target" in
		FreeBSD-*|pkg|apt|dpkg|dnf|microdnf|rpm|apk-tools|pacman|zypper|xbps|ca_root_nss|ca-certificates|ca-certificates-bundle|ca-certificates-mozilla)
			printf '[error] refusing to remove core system package %s\n' "$target" >&2
			exit 2
			;;
		dsu)
			if [ -x /sbin/rcd ]; then
				printf '[error] refusing to remove rcd service helper dsu\n' >&2
				exit 2
			fi
			;;
	esac
	if command -v pkg >/dev/null 2>&1; then
		printf '$ pkg delete -y -- %s && pkg autoremove -y && pkg clean -ay\n' "$target"
		ASSUME_ALWAYS_YES=yes pkg delete -y -- "$target"
		ASSUME_ALWAYS_YES=yes pkg autoremove -y
		ASSUME_ALWAYS_YES=yes pkg clean -ay
	elif command -v apt-get >/dev/null 2>&1; then
		printf '$ apt-get autoremove --purge -y -- %s && apt-get clean\n' "$target"
		DEBIAN_FRONTEND=noninteractive apt-get autoremove --purge -y -- "$target"
		apt-get clean
	elif command -v apk >/dev/null 2>&1; then
		printf '$ apk del -- %s\n' "$target"
		apk del -- "$target"
	elif command -v dnf >/dev/null 2>&1; then
		printf '$ dnf remove -y -- %s && dnf clean packages\n' "$target"
		dnf remove -y -- "$target"
		dnf clean packages >/dev/null 2>&1 || :
	elif command -v microdnf >/dev/null 2>&1; then
		printf '$ microdnf remove -y -- %s && microdnf clean all\n' "$target"
		microdnf remove -y -- "$target"
		microdnf clean all >/dev/null 2>&1 || :
	elif command -v pacman >/dev/null 2>&1; then
		printf '$ pacman -Rs --noconfirm -- %s\n' "$target"
		pacman -Rs --noconfirm -- "$target"
	elif command -v zypper >/dev/null 2>&1; then
		printf '$ zypper --non-interactive remove --clean-deps -- %s\n' "$target"
		zypper --non-interactive remove --clean-deps -- "$target"
	elif command -v xbps-remove >/dev/null 2>&1; then
		printf '$ xbps-remove -Ry -- %s\n' "$target"
		xbps-remove -Ry -- "$target"
	else
		printf '[error] No supported package manager found in guest.\n' >&2
		exit 127
	fi
}

cmd_pkg_upgrade() {
	ensure_container_pkg_quirks 0
	if command -v pkg >/dev/null 2>&1; then
		printf '$ pkg update && pkg upgrade -y\n'
		env ASSUME_ALWAYS_YES=yes pkg update
		env ASSUME_ALWAYS_YES=yes pkg upgrade -y
	elif command -v apt-get >/dev/null 2>&1; then
		printf '$ apt-get update && apt-get upgrade -y\n'
		export DEBIAN_FRONTEND=noninteractive
		apt-get update
		apt-get upgrade -y \
			-o Dpkg::Options::=--force-confdef \
			-o Dpkg::Options::=--force-confold
	elif command -v apk >/dev/null 2>&1; then
		printf '$ apk update && apk upgrade\n'
		apk update
		apk upgrade
	elif command -v dnf >/dev/null 2>&1; then
		printf '$ dnf upgrade -y\n'
		dnf upgrade -y
	elif command -v microdnf >/dev/null 2>&1; then
		printf '$ microdnf upgrade -y\n'
		microdnf upgrade -y
	elif command -v pacman >/dev/null 2>&1; then
		printf '$ pacman -Syu --noconfirm\n'
		pacman -Syu --noconfirm
	elif command -v zypper >/dev/null 2>&1; then
		printf '$ zypper --non-interactive update\n'
		zypper --non-interactive update
	elif command -v xbps-install >/dev/null 2>&1; then
		printf '$ xbps-install -Syu\n'
		xbps-install -Syu
	else
		printf '[error] No supported package manager found in guest.\n' >&2
		exit 127
	fi
}

rcctl_manages() {
	svc="$1"
	[ -S /var/run/rcd.sock ] && command -v rcctl >/dev/null 2>&1 || return 1
	rcctl status 2>/dev/null | awk -v s="$svc" 'NR>2 && $1==s { found=1 } END { exit !found }'
}

freebsd_rcvar() {
	svc="$1"
	_r="${FJORD_GUEST_ROOT:-}"
	[ -f "${_r}/etc/rc.subr" ] && [ -x "${_r}/usr/sbin/service" ] || return 1
	rv=$("${_r}/usr/sbin/service" "$svc" rcvar 2>/dev/null | awk -F= '/^[A-Za-z_][A-Za-z0-9_]*=/ { print $1; exit }')
	if [ -n "$rv" ]; then
		printf '%s\n' "$rv"
		return 0
	fi
	return 1
}

freebsd_rcvar_enabled() {
	rv="$1"
	_r="${FJORD_GUEST_ROOT:-}"
	if [ -z "$_r" ] && command -v sysrc >/dev/null 2>&1; then
		sysrc -n "$rv" 2>/dev/null || printf 'NO'
		return 0
	fi
	val=""
	for cf in "${_r}/etc/defaults/rc.conf" "${_r}/etc/rc.conf" "${_r}/etc/rc.conf.local"; do
		[ -r "$cf" ] || continue
		v=$(awk -F= -v k="$rv" '$1==k { sub(/^[^=]*=/, ""); gsub(/^["'\'']|["'\'']$/, ""); val=$0 } END { if (val!="") print val }' "$cf" 2>/dev/null || :)
		[ -n "$v" ] && val="$v"
	done
	printf '%s' "${val:-NO}"
}

cmd_svc_list() {
	_r="${FJORD_GUEST_ROOT:-}"
	if [ -S /var/run/rcd.sock ] && command -v rcctl >/dev/null 2>&1; then
		rcctl status 2>/dev/null | awk 'NR>2 && NF>=2 {print "rcctl", $1, $2}' || :
	fi
	if [ -f "${_r}/etc/rc.subr" ] && [ -x "${_r}/usr/sbin/service" ]; then
		for s in sshd cron ntpd syslogd local_unbound dma inetd; do
			if [ -x "${_r}/etc/rc.d/$s" ]; then
				rv=$(freebsd_rcvar "$s" || :)
				[ -n "$rv" ] || continue
				en=$(freebsd_rcvar_enabled "$rv")
				st=stopped
				"${_r}/usr/sbin/service" "$s" onestatus >/dev/null 2>&1 && st=running
				printf 'rcd %s %s %s\n' "$s" "$st" "$en"
			fi
		done
		for f in "${_r}"/usr/local/etc/rc.d/*; do
			[ -x "$f" ] && [ -f "$f" ] || continue
			s=$(basename "$f")
			case "$s" in
				pkg_triggers) continue ;;
			esac
			if grep -qE '^# *KEYWORDS:.*(^|[[:space:]])nostart([[:space:]]|$)' "$f" 2>/dev/null; then
				continue
			fi
			rv=$(freebsd_rcvar "$s" || :)
			[ -n "$rv" ] || continue
			en=$(freebsd_rcvar_enabled "$rv")
			st=stopped
			"${_r}/usr/sbin/service" "$s" onestatus >/dev/null 2>&1 && st=running
			printf 'rcd %s %s %s\n' "$s" "$st" "$en"
		done
		return 0
	fi
	if [ -d /run/systemd/system ] && command -v systemctl >/dev/null 2>&1; then
		systemctl list-unit-files --type=service --no-legend --no-pager 2>/dev/null |
			awk '$2 == "enabled" || $2 == "disabled" || $2 == "generated" || $2 == "enabled-runtime" { sub(/\.service$/, "", $1); if ($1 !~ /@$/ && $1 !~ /^(systemd-|dbus|getty|console-getty|container-getty|user-runtime-dir|kmod|udev)/) print $1, $2 }' |
			while read -r s ustate; do
				[ -n "$s" ] || continue
				st=stopped
				systemctl is-active --quiet "${s}.service" 2>/dev/null && st=running
				en=NO
				case "$ustate" in
					enabled|enabled-runtime) en=YES ;;
					generated) systemctl is-enabled --quiet "${s}.service" 2>/dev/null && en=YES ;;
				esac
				printf 'rcd %s %s %s\n' "$s" "$st" "$en"
			done
		return 0
	fi
	if command -v rc-service >/dev/null 2>&1 && command -v rc-update >/dev/null 2>&1 && [ -d /etc/init.d ]; then
		for f in /etc/init.d/*; do
			[ -x "$f" ] && [ -f "$f" ] || continue
			s=$(basename "$f")
			case "$s" in
				functions.sh|devfs|dmesg|mdev|hwdrivers|modules|sysctl|bootmisc|hostname|mount-ro|killprocs|savecache|networking|urandom|localmount|root|swap|fsck|procfs|sysfs|cgroups) continue ;;
			esac
			st=stopped
			rc-service "$s" status >/dev/null 2>&1 && st=running
			en=NO
			[ -e "/etc/runlevels/default/$s" ] && en=YES
			printf 'rcd %s %s %s\n' "$s" "$st" "$en"
		done
		return 0
	fi
	if command -v sv >/dev/null 2>&1 && [ -d /etc/sv ]; then
		for d in /etc/sv/*; do
			[ -d "$d" ] || continue
			s=$(basename "$d")
			st=stopped
			if [ -e "/var/service/$s" ] && sv status "$s" 2>/dev/null | grep -q '^run:'; then
				st=running
			fi
			en=NO
			[ -L "/var/service/$s" ] && en=YES
			printf 'rcd %s %s %s\n' "$s" "$st" "$en"
		done
		return 0
	fi
	if [ -d /etc/init.d ]; then
		for f in /etc/init.d/*; do
			[ -x "$f" ] && [ -f "$f" ] || continue
			s=$(basename "$f")
			case "$s" in
				README|skeleton|rc|rcS|halt|reboot|single|killprocs|sendsigs|umount*|hwclock*|procps|kmod|mount*|checkroot*|checkfs*|bootlogs|motd|brightness|urandom|networking) continue ;;
			esac
			st=stopped
			"$f" status >/dev/null 2>&1 && st=running
			en=NO
			ls /etc/rc2.d/S*"$s" >/dev/null 2>&1 && en=YES
			printf 'rcd %s %s %s\n' "$s" "$st" "$en"
		done
	fi
}

cmd_svc_control() {
	svc="${1:-}"
	act="${2:-}"
	if [ -z "$svc" ] || [ -z "$act" ]; then
		printf '[error] service name and action are required\n' >&2
		exit 2
	fi
	_r="${FJORD_GUEST_ROOT:-}"
	tmp=$(mktemp /tmp/fjord-svc.XXXXXX 2>/dev/null || printf '/tmp/fjord-svc.%s' "$$")
	rc=0
	if rcctl_manages "$svc"; then
		rcctl "$act" "$svc" >"$tmp" 2>&1 </dev/null || rc=$?
	elif [ -f "${_r}/etc/rc.subr" ] && [ -x "${_r}/usr/sbin/service" ]; then
		"${_r}/usr/sbin/service" "$svc" "one${act}" >"$tmp" 2>&1 </dev/null || rc=$?
	elif [ -d /run/systemd/system ] && command -v systemctl >/dev/null 2>&1; then
		systemctl "$act" "${svc}.service" >"$tmp" 2>&1 </dev/null || rc=$?
	elif command -v rc-service >/dev/null 2>&1 && [ -x "${_r}/etc/init.d/$svc" ]; then
		rc-service "$svc" "$act" >"$tmp" 2>&1 </dev/null || rc=$?
	elif command -v sv >/dev/null 2>&1 && [ -d "${_r}/etc/sv/$svc" ]; then
		sv "$act" "$svc" >"$tmp" 2>&1 </dev/null || rc=$?
	elif [ -x "${_r}/etc/init.d/$svc" ]; then
		"${_r}/etc/init.d/$svc" "$act" >"$tmp" 2>&1 </dev/null || rc=$?
	else
		rm -f "$tmp"
		printf '[error] No supported service manager found for %s.\n' "$svc" >&2
		exit 127
	fi
	if [ -f "$tmp" ]; then
		cat "$tmp"
		rm -f "$tmp"
	fi
	return "$rc"
}

cmd_svc_enable() {
	svc="${1:-}"
	val="${2:-NO}"
	if [ -z "$svc" ]; then
		printf '[error] service name is required\n' >&2
		exit 2
	fi
	_r="${FJORD_GUEST_ROOT:-}"
	if rcctl_manages "$svc"; then
		if [ "$val" = "YES" ]; then
			rcctl enable "$svc"
		else
			rcctl disable "$svc"
		fi
		return 0
	fi
	if [ -f "${_r}/etc/rc.subr" ] && [ -x "${_r}/usr/sbin/service" ]; then
		rv=$(freebsd_rcvar "$svc" || :)
		if [ -z "$rv" ]; then
			printf '[error] service %s has no rcvar\n' "$svc" >&2
			exit 2
		fi
		if [ -z "$_r" ] && command -v sysrc >/dev/null 2>&1; then
			sysrc "${rv}=${val}"
		else
			tmp="${_r}/etc/rc.conf.fjord.$$"
			awk -F= -v k="$rv" '$1 != k { print }' "${_r}/etc/rc.conf" > "$tmp" 2>/dev/null || :
			printf '%s="%s"\n' "$rv" "$val" >> "$tmp"
			cat "$tmp" > "${_r}/etc/rc.conf"
			rm -f "$tmp"
		fi
		return 0
	fi
	if [ -d "${_r}/run/systemd/system" ] && command -v systemctl >/dev/null 2>&1; then
		if [ "$val" = "YES" ]; then
			systemctl enable "${svc}.service"
		else
			systemctl disable "${svc}.service"
		fi
		return 0
	fi
	if command -v rc-update >/dev/null 2>&1 && [ -x "${_r}/etc/init.d/$svc" ]; then
		if [ "$val" = "YES" ]; then
			rc-update add "$svc" default
		else
			rc-update del "$svc" default
		fi
		return 0
	fi
	if command -v sv >/dev/null 2>&1 && [ -d "${_r}/etc/sv/$svc" ]; then
		if [ "$val" = "YES" ]; then
			mkdir -p "${_r}/var/service"
			ln -snf "${_r}/etc/sv/$svc" "${_r}/var/service/$svc"
		else
			rm -f "${_r}/var/service/$svc"
		fi
		return 0
	fi
	if command -v update-rc.d >/dev/null 2>&1 && [ -x "${_r}/etc/init.d/$svc" ]; then
		if [ "$val" = "YES" ]; then
			update-rc.d "$svc" enable
		else
			update-rc.d "$svc" disable
		fi
		return 0
	fi
	if command -v systemctl >/dev/null 2>&1 && [ ! -d "${_r}/run/systemd/system" ]; then
		printf '[error] Cannot enable %s at boot: systemd is not running as PID 1 in this container.\n' "$svc" >&2
		exit 1
	fi
	printf '[error] Cannot configure boot startup for %s in this container (no active init system).\n' "$svc" >&2
	exit 127
}

main() {
	subcmd="${1:-}"
	if [ -n "$subcmd" ]; then
		shift
	fi
	case "$subcmd" in
		provision)    cmd_provision "$@" ;;
		pkg-list)     cmd_pkg_list ;;
		pkg-install)  cmd_pkg_install "$@" ;;
		pkg-remove)   cmd_pkg_remove "$@" ;;
		pkg-upgrade)  cmd_pkg_upgrade ;;
		svc-list)     cmd_svc_list ;;
		svc-control)  cmd_svc_control "$@" ;;
		svc-enable)   cmd_svc_enable "$@" ;;
		*)
			printf '[error] unknown guest command: %s\n' "$subcmd" >&2
			exit 2
			;;
	esac
}

main "$@" </dev/null
