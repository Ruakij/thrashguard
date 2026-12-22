#!/bin/sh
set -e
# Only stopped: whether the service is enabled survives a reinstall, postremove drops it on purge.
if [ "$1" = remove ] || [ "$1" = 0 ]; then
	if [ -d /run/systemd/system ]; then
		systemctl stop thrashguard.service || true
	fi
fi
