#!/bin/sh
# Starts and stops Deskbridge on a QNAP NAS: what App Center runs when the
# app is started, stopped or removed, and what the NAS runs as it starts
# up. The program does the work itself (see cmd/deskbridge-steamos's
# qnap.go); this only finds it and passes the word on.
#
# From a terminal on the NAS, as an administrator:
#   /etc/init.d/Deskbridge.sh status           what is running, and the password
#   /etc/init.d/Deskbridge.sh password show    the password clients need
#   /etc/init.d/Deskbridge.sh password         make a new password
#   /etc/init.d/Deskbridge.sh probe            everything about the screen, for when there is no picture
CONF=/etc/config/qpkg.conf
QPKG_NAME="Deskbridge"
QPKG_ROOT=`/sbin/getcfg $QPKG_NAME Install_Path -f ${CONF}`
PROGRAM="$QPKG_ROOT/deskbridge-qnap"
export QNAP_QPKG=$QPKG_NAME

case "$1" in
  start)
    ENABLED=$(/sbin/getcfg $QPKG_NAME Enable -u -d FALSE -f $CONF)
    if [ "$ENABLED" != "TRUE" ]; then
        echo "$QPKG_NAME is disabled."
        exit 1
    fi
    /bin/chmod 755 "$PROGRAM"
    "$PROGRAM" start
    ;;

  stop)
    "$PROGRAM" stop
    ;;

  restart)
    $0 stop
    $0 start
    ;;

  remove)
    "$PROGRAM" stop
    ;;

  status|probe|password|version)
    "$PROGRAM" "$@"
    ;;

  *)
    echo "Usage: $0 {start|stop|restart|status|password [show|choose]|probe}"
    exit 1
esac

exit 0
