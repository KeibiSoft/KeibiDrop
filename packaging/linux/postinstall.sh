#!/bin/sh
# SPDX-License-Identifier: AGPL-3.0-only
# Copyright (c) 2026 KeibiSoft S.R.L.
#
# Runs as root when the keibidrop package is installed or upgraded.
#
# Teleport mounts its folder with allow_other, so that a program that runs as
# another user (a database, a helper of the file manager) can read it. A normal
# user may use allow_other only when /etc/fuse.conf holds the line
# user_allow_other. This script adds that line when no active one is there.
# It appends. It never rewrites or removes a line of the file, and it tells the
# person what it added.
set -e

# The variable is for the package's own test.
conf="${KEIBIDROP_FUSE_CONF:-/etc/fuse.conf}"

if [ -f "$conf" ] && grep -Eq '^[[:space:]]*user_allow_other[[:space:]]*(#.*)?$' "$conf"; then
	exit 0
fi

{
	# A file that holds text gets an empty line first, so the new lines start
	# on a line of their own also when the last one has no line end.
	if [ -s "$conf" ]; then
		printf '\n'
	fi
	printf '# Added by the keibidrop package: Teleport mounts with allow_other.\n'
	printf 'user_allow_other\n'
} >>"$conf"

echo "keibidrop: added the line user_allow_other to $conf."
echo "keibidrop: with it, a FUSE folder of one user can be read by the other users of this machine. Teleport needs that."
echo "keibidrop: the line stays when the package is removed. Delete it from $conf to undo the change."
