#!/bin/sh
# Assemble the container image's root in $2 from the full root in $1:
# only the programs garner runs (createrepo_c, rpmsign, gpg, gpg-agent,
# gpgconf), rpm to inspect packages and signatures, a shell for CI jobs,
# the shared libraries they load, and the data and modules they open at
# run time. The rpm database is copied whole, so image scanners list every
# package these files came from.
set -eu
src=$1 dst=$2

progs="
/usr/bin/createrepo_c
/usr/bin/rpmsign
/usr/bin/rpm
/usr/bin/rpmkeys
/usr/bin/gpg
/usr/bin/gpg-agent
/usr/bin/gpgconf
/usr/libexec/gpg-protect-tool
/usr/libexec/gpg-preset-passphrase
/usr/libexec/keyboxd
/usr/bin/bash
/usr/bin/coreutils
/usr/bin/grep
/usr/bin/sed
"
# Opened at run time rather than linked: rpm's macros and rpmrc, OpenSSL's
# configuration and providers, the CA bundle garner's HTTPS client reads,
# glibc's character set modules, and the users.
data="
/usr/lib/rpm
/etc/rpm
/usr/lib64/ossl-modules
/etc/pki
/etc/crypto-policies
/usr/share/crypto-policies
/usr/lib64/gconv
/etc/passwd
/etc/group
/etc/nsswitch.conf
/usr/lib/sysimage/rpm
"

# copy PATH: PATH from $src to the same place in $dst, through symlinks in
# its directories (/lib64 is usr/lib64), keeping the file itself a symlink
# when it is one, plus its target.
copy() {
	p=$(chroot "$src" /usr/bin/realpath -s "$1")
	[ -e "$src$p" ] || [ -L "$src$p" ] || return 0
	d=$(chroot "$src" /usr/bin/realpath "$(dirname "$p")")
	mkdir -p "$dst$d"
	cp -a "$src$p" "$dst$d/"
	if [ -L "$src$p" ]; then
		copy "$(chroot "$src" /usr/bin/realpath "$p")"
	fi
}

for d in bin sbin lib lib64; do cp -a "$src/$d" "$dst/"; done
mkdir -p "$dst/usr/bin" "$dst/usr/sbin" "$dst/usr/lib" "$dst/usr/lib64" "$dst/usr/libexec"

for p in $progs; do
	[ -e "$src$p" ] || { echo "container-root: $p missing" >&2; exit 1; }
	copy "$p"
	chroot "$src" /usr/lib64/ld-linux-x86-64.so.2 --list "$p" |
		grep -o '/[^ ]*' | while read -r l; do copy "$l"; done
done
for p in $data; do
	if [ -e "$src$p" ]; then (cd "$src" && cp -a --parents ".$p" "$dst/"); fi
done
# coreutils is one program; each command is a two-line script that runs it.
grep -l -- '--coreutils-prog-shebang' "$src"/usr/bin/* | while read -r f; do cp -a "$f" "$dst/usr/bin/"; done
ln -s bash "$dst/usr/bin/sh"

# Libraries the data above loads (OpenSSL providers, gconv modules).
for m in $(cd "$dst" && find usr/lib64/ossl-modules usr/lib64/gconv -name '*.so' 2>/dev/null); do
	chroot "$src" /usr/lib64/ld-linux-x86-64.so.2 --list "/$m" 2>/dev/null |
		grep -o '/[^ ]*' | while read -r l; do copy "$l"; done
done

mkdir -p -m 1777 "$dst/tmp"
mkdir -p "$dst/var/lib/garner" "$dst/etc/garner"
chown "$(chroot "$src" id -u garner):$(chroot "$src" id -g garner)" "$dst/var/lib/garner"
chmod 0700 "$dst/var/lib/garner"
ldconfig -r "$dst"
