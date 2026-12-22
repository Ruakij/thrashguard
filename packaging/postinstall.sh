#!/bin/sh
set -e
reenable="${DPKG_ROOT:-}/var/lib/thrashguard.reenable"
# $2 is the version configured before, empty on the first install only. The service is enabled then, and when
# preinstall saw a removal that disabled it. Any other install keeps the choice of the admin. Enabling works
# without a running systemd, as in an image build.
if [ -z "$2" ] || [ -e "$reenable" ]; then
	if command -v systemctl >/dev/null; then
		systemctl enable thrashguard.service || true
	fi
	rm -f "$reenable"
fi
if [ -d /run/systemd/system ]; then
	systemctl daemon-reload
	if systemctl is-enabled --quiet thrashguard.service; then
		systemctl restart thrashguard.service
	else
		systemctl try-restart thrashguard.service || true
	fi
fi
