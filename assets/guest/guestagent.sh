#!/bin/sh
# Run in a project VM at the end of every setup, after sync.sh, and again by a launch that found the
# VM's clock off. It prints one line, such as "agent=up init=systemd time=1800000000": whether Lima's
# guest agent runs (up or down), which sets the VM's clock from the host's, what runs the VM's
# services (systemd or openrc), and the VM's time in seconds since 1970. The host decides what to say
# about them: this only reports.
agent=down init=openrc
if [ -d /run/systemd/system ]; then
  init=systemd
  if systemctl is-active lima-guestagent; then agent=up; fi
# OpenRC (Alpine), as root: a pid file only root can read makes a service look crashed. It answers for
# the service's supervisor, which can run on with no guest agent, so the process is asked for too.
elif sudo -n rc-service lima-guestagent status && pgrep -x lima-guestagent; then
  agent=up
fi >/dev/null 2>&1 </dev/null
# A line of its own, even after a ~/.profile that printed without ending its line.
printf '\nagent=%s init=%s time=%s\n' "$agent" "$init" "$(date +%s)"
