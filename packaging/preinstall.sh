#!/bin/sh
set -e
# The prerm of 0.2.1 and older disables the service on remove. An install over what such a removal left behind
# has postinstall enable it again.
if [ "$1" = install ] && [ -n "$2" ] && dpkg --compare-versions "$2" le 0.2.1; then
	: >"${DPKG_ROOT:-}/var/lib/thrashguard.reenable"
fi
