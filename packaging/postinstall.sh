#!/bin/sh
set -e
if [ -d /run/systemd/system ]; then
	systemctl daemon-reload
	systemctl enable thrashguard.service
	systemctl restart thrashguard.service
fi
