#!/bin/sh
# Runs Deskbridge's installer (or its probe) on a jailbroken Kindle. The
# two items in the library, Deskbridge and Deskbridge Probe, run this.
#
#   setup.sh install   set Deskbridge to start with the Kindle, start it
#                      now, and show the address and password
#   setup.sh probe     write deskbridge/probe.txt: what this Kindle says
#                      about its screen and touch screen

D=/mnt/us/deskbridge
WHAT="${1:-install}"

# This needs to be the Kindle's administrator. Most jailbreaks run library
# items as that already; if not, use the helper they install. (Tried once.)
if [ "$(id -u)" != "0" ] && [ -x /var/local/mkk/su ] && [ "$2" != "again" ]; then
    exec /var/local/mkk/su -s /bin/ash -c "/bin/sh $D/setup.sh $WHAT again"
fi

exec >"$D/setup.log" 2>&1
echo "$WHAT, $(date), user $(id -u)"

if [ ! -f "$D/deskbridge-kindle" ]; then
    eips 2 6 "Deskbridge: copy the deskbridge folder to the Kindle"
    exit 1
fi
# Run from a copy, never from the drive itself (see README: KINDLE).
T=/tmp/deskbridge-kindle.setup
rm -f "$T"
if ! cp "$D/deskbridge-kindle" "$T" || ! chmod 755 "$T"; then
    eips 2 6 "Deskbridge: no room to run it. See deskbridge/setup.log"
    df -k /tmp
    exit 1
fi
"$T" "$WHAT"
CODE=$?
rm -f "$T"
echo "ended with code $CODE"
[ "$CODE" = 0 ] || eips 2 5 "Deskbridge did not finish (code $CODE): see deskbridge/setup.log"
exit 0
