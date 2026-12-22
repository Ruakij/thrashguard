#!/bin/sh
set -e
if [ "$1" = purge ]; then
	rm -f "${DPKG_ROOT:-}/etc/systemd/system/multi-user.target.wants/thrashguard.service" "${DPKG_ROOT:-}/var/lib/thrashguard.reenable"
fi
