#!/bin/bash
# Deskbridge: lets a Deskbridge client on another computer see and control
# this Batocera. Batocera runs this with "start" as it starts up and
# "stop" as it shuts down, if the service is switched on (MAIN MENU >
# SYSTEM SETTINGS > SERVICES > DESKBRIDGE).
APP=/userdata/system/deskbridge/deskbridge-batocera
[ -f "$APP" ] || { echo "Deskbridge is not at $APP"; exit 1; }
chmod +x "$APP" 2>/dev/null
case "$1" in
  start)   "$APP" start ;;
  stop)    "$APP" stop ;;
  restart) "$APP" restart ;;
  status)  "$APP" status ;;
esac
exit 0
