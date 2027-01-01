#!/bin/sh
# Name: Deskbridge
# Author: Deskbridge
# DontUseFBInk

# Sets Deskbridge to start with the Kindle, starts it now, and shows the
# address and password a client needs. With a file named disable.txt in
# the deskbridge folder it does the opposite. The work is in
# deskbridge/setup.sh.
exec /bin/sh /mnt/us/deskbridge/setup.sh install
