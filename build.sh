#!/bin/sh
# Builds Deskbridge and packs it into one setup program:
#   dist/Deskbridge-Setup-<version>.exe
# Needs only Go (1.24 or later). Run from any shell, including Git Bash.
set -e
cd "$(dirname "$0")"

VERSION=$(tr -d ' \r\n' < VERSION)
LDFLAGS="-s -w -X deskbridge/internal/proto.Version=$VERSION"
PAYLOAD=cmd/deskbridge-setup/payload
export CGO_ENABLED=0
mkdir -p dist

echo "Deskbridge $VERSION"

# Icon and version details for each program (see tools/winres).
stamp() { go run ./tools/winres -dir "cmd/$1" -version "$VERSION" -desc "$2" -file "$1.exe"; }
stamp deskbridge-server "Deskbridge server"
stamp deskbridge-client "Deskbridge client"
stamp deskbridge-setup  "Deskbridge Setup"

# The server and client, for both processor types, compressed into the
# folder the setup program is built from.
rm -f "$PAYLOAD"/*.gz
for arch in arm64 amd64; do
	GOOS=windows GOARCH=$arch go build -trimpath -ldflags "$LDFLAGS" -o "dist/server-$arch.exe" ./cmd/deskbridge-server
	GOOS=windows GOARCH=$arch go build -trimpath -ldflags "$LDFLAGS -H windowsgui" -o "dist/client-$arch.exe" ./cmd/deskbridge-client
	gzip -9 -n -c "dist/server-$arch.exe" > "$PAYLOAD/server-$arch.exe.gz"
	gzip -9 -n -c "dist/client-$arch.exe" > "$PAYLOAD/client-$arch.exe.gz"
	rm "dist/server-$arch.exe" "dist/client-$arch.exe"
done
gzip -9 -n -c README.txt > "$PAYLOAD/README.txt.gz"

# The setup program is built for x64 only: Arm PCs run it under emulation,
# and it installs the native programs.
GOOS=windows GOARCH=amd64 go build -trimpath -ldflags "$LDFLAGS -H windowsgui" \
	-o "dist/Deskbridge-Setup-$VERSION.exe" ./cmd/deskbridge-setup

# The relay (see README: INTERNET) runs on Linux, as a container.
GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "$LDFLAGS" -o dist/deskbridge-relay ./cmd/deskbridge-relay

# The server for a Steam Deck (see README: STEAM DECK). Its screen reader
# for Game mode is a small C program that uses the PipeWire library, so the
# PipeWire development files are needed to build it (libpipewire-0.3-dev).
# It is built against whatever version is here and runs with the Deck's own.
if pkg-config --exists libpipewire-0.3; then
	gcc -O2 -Wall -o cmd/deskbridge-steamos/pwgrab/deskbridge-pwgrab cmd/deskbridge-steamos/pwgrab/pwgrab.c \
		$(pkg-config --cflags --libs libpipewire-0.3) -lm
	GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -ldflags "$LDFLAGS" -o dist/deskbridge-steamos ./cmd/deskbridge-steamos
	echo "Built dist/deskbridge-steamos"
	# The same server for a Raspberry Pi running Batocera (see README: BATOCERA): its
	# "batocera" edition, and a zip laid out like Batocera's network
	# share, so that unpacking it there puts the program and the script
	# that starts it in their places.
	GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -trimpath -ldflags "$LDFLAGS -X main.edition=batocera" -o dist/deskbridge-batocera ./cmd/deskbridge-steamos
	echo "Built dist/deskbridge-batocera"
	WORK=$(mktemp -d)
	mkdir -p "$WORK/system/deskbridge" "$WORK/system/services"
	cp dist/deskbridge-batocera "$WORK/system/deskbridge/"
	cp cmd/deskbridge-steamos/batocera-service.sh "$WORK/system/services/deskbridge"
	chmod 755 "$WORK/system/deskbridge/deskbridge-batocera" "$WORK/system/services/deskbridge"
	rm -f "dist/Deskbridge-$VERSION-Batocera.zip"
	(cd "$WORK" && zip -q -r out.zip system)
	mv "$WORK/out.zip" "dist/Deskbridge-$VERSION-Batocera.zip"
	rm -rf "$WORK"
	echo "Built dist/Deskbridge-$VERSION-Batocera.zip"
	# And for a jailbroken Kindle (see README: KINDLE): its "kindle"
	# edition, for the Kindle's 32-bit Arm processor, and a zip laid out
	# like the Kindle's drive, so that unpacking it there puts the
	# program's folder and its two library items in their places.
	GOOS=linux GOARCH=arm GOARM=7 CGO_ENABLED=0 go build -trimpath -ldflags "$LDFLAGS -X main.edition=kindle" -o dist/deskbridge-kindle ./cmd/deskbridge-steamos
	echo "Built dist/deskbridge-kindle"
	WORK=$(mktemp -d)
	cp -r kindle/. "$WORK/"
	cp dist/deskbridge-kindle "$WORK/deskbridge/"
	# (Scripts with Windows line endings would not run on the Kindle.)
	if grep -l "$(printf '\r')" "$WORK/deskbridge/setup.sh" "$WORK"/documents/*.sh cmd/deskbridge-steamos/kindle-upstart.conf; then echo "A Kindle script has Windows line endings."; exit 1; fi
	rm -f "dist/Deskbridge-$VERSION-Kindle.zip"
	(cd "$WORK" && zip -q -r out.zip deskbridge documents)
	mv "$WORK/out.zip" "dist/Deskbridge-$VERSION-Kindle.zip"
	rm -rf "$WORK"
	echo "Built dist/Deskbridge-$VERSION-Kindle.zip"
	# And for a QNAP NAS showing HD Station (see README: QNAP NAS): its
	# "qnap" edition, and the package App Center installs it from. The
	# package is put together with QNAP's own kit, QDK (github.com/
	# qnap-dev/QDK): say where a copy of it is with QDK_DIR, or have it in
	# a folder called QDK beside this one. Without it only the program is
	# built, which is all a NAS that already has the app needs to update.
	GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -ldflags "$LDFLAGS -X main.edition=qnap" -o dist/deskbridge-qnap ./cmd/deskbridge-steamos
	echo "Built dist/deskbridge-qnap"
	QDK_DIR="${QDK_DIR:-../QDK}"
	if [ -f "$QDK_DIR/shared/bin/qbuild" ]; then
		# App Center allows a version ten characters: 1.14.0-alpha.25
		# becomes 1.14.0a25 there (as the server itself tells App Center
		# after it updates: see qnap.go).
		QVER=$(echo "$VERSION" | sed -e 's/-alpha\./a/' -e 's/-beta\./b/')
		WORK=$(mktemp -d)
		mkdir -p "$WORK/kit" "$WORK/app/x86_64" "$WORK/bin"
		cp -r "$QDK_DIR/shared/." "$WORK/kit/"
		printf 'QDK_VERSION=2.5.4\nQDK_PATH="%s"\n' "$WORK/kit" > "$WORK/kit/qdk.conf"
		# The kit copies the app's files with rsync and says nothing if
		# that fails, which would make a package with nothing in it: have
		# it use cp, which is always there.
		sed -i 's|local copy_cmd="/usr/bin/rsync --exclude=.svn $opts ${dir}/. build.$$/ 2>/dev/null"|local copy_cmd="/bin/cp -a ${dir}/. build.$$/"|' "$WORK/kit/bin/qbuild"
		grep -q 'local copy_cmd="/bin/cp -a' "$WORK/kit/bin/qbuild" || { echo "QDK has changed: build.sh needs looking at."; exit 1; }
		${CC:-gcc} -O2 -w -o "$WORK/bin/qpkg_encrypt" "$QDK_DIR/src/qpkg_encrypt.c"
		cp -r qnap/. "$WORK/app/"
		cp dist/deskbridge-qnap "$WORK/app/x86_64/"
		sed -i "s/^QPKG_VER=.*/QPKG_VER=\"$QVER\"/" "$WORK/app/qpkg.cfg"
		(cd "$WORK/app" && PATH="$WORK/bin:$PATH" QDK_PATH="$WORK/kit" bash "$WORK/kit/bin/qbuild" --build-arch x86_64 --build-dir out >"$WORK/log" 2>&1) || { cat "$WORK/log"; exit 1; }
		cp "$WORK/app/out/Deskbridge_${QVER}_x86_64.qpkg" "dist/Deskbridge-$VERSION-QNAP.qpkg"
		# (The server is some megabytes; a package much smaller has lost it.)
		[ "$(wc -c < "dist/Deskbridge-$VERSION-QNAP.qpkg")" -gt 2000000 ] || { echo "The QNAP package came out without the server in it."; cat "$WORK/log"; exit 1; }
		rm -rf "$WORK"
		echo "Built dist/Deskbridge-$VERSION-QNAP.qpkg"
	else
		echo "Not building the QNAP package: QDK is not at $QDK_DIR."
	fi
else
	echo "Not building the Steam Deck server: the PipeWire development files are not installed."
fi

echo "Built dist/Deskbridge-Setup-$VERSION.exe and dist/deskbridge-relay"
