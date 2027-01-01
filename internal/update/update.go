// Package update finds, downloads and checks new versions of Deskbridge.
//
// Releases are published on GitHub as a setup program plus a small signature
// file. A setup program is only ever run after its signature has been
// checked against the public key built into this package, so a release that
// was not signed with the matching private key (kept as a secret of the
// GitHub repository) is refused, wherever it came from.
package update

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Repo is the GitHub repository releases are published in.
const Repo = "davidkozera/Deskbridge"

// MaxInstaller bounds what is accepted as a setup program.
const MaxInstaller = 100 << 20

// apiBase and downloadPrefix are variables so tests can point them at a
// local server.
var (
	apiBase        = "https://api.github.com/repos/" + Repo
	downloadPrefix = "https://github.com/" + Repo + "/releases/download/"
	// trusted is the key signatures are checked against: always PublicKey,
	// except in builds made for testing (see seam_test_build.go).
	trusted = PublicKey
)

// Release channels, from the least settled to the most. A PC follows one
// channel; the more settled ones are always acceptable to it too, so a PC
// on Alpha also takes a Beta or Mainline version that is newer.
const (
	Alpha = iota
	Beta
	Mainline
)

// ChannelName is a channel's name as shown to the person.
func ChannelName(channel int) string {
	switch channel {
	case Alpha:
		return "Alpha"
	case Beta:
		return "Beta"
	}
	return "Mainline"
}

// ChannelKey is a channel's name in settings files, and ChannelFromKey reads
// it back (anything unknown is Mainline).
func ChannelKey(channel int) string { return strings.ToLower(ChannelName(channel)) }

func ChannelFromKey(key string) int {
	switch strings.ToLower(strings.TrimSpace(key)) {
	case "alpha":
		return Alpha
	case "beta":
		return Beta
	}
	return Mainline
}

// Floor is the first version that understands channels. Nothing is ever
// moved back to a version before it.
const Floor = "1.10.0"

// Version is a parsed version: "1.2.3" on Mainline, or "1.2.3-alpha.4" and
// "1.2.3-beta.4" for the fourth Alpha or Beta build leading up to 1.2.3.
type Version struct {
	N       [3]int
	Channel int
	Build   int // 0 on Mainline
}

func number(s string) (int, bool) {
	if len(s) == 0 || len(s) > 5 {
		return 0, false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return 0, false
		}
	}
	n, err := strconv.Atoi(s)
	return n, err == nil
}

// Parse reads a version. Anything else ("dev") is not a version, and such
// builds neither offer nor accept updates.
func Parse(v string) (Version, bool) {
	core, pre, isPre := strings.Cut(strings.TrimPrefix(strings.TrimSpace(v), "v"), "-")
	out := Version{Channel: Mainline}
	parts := strings.Split(core, ".")
	if len(parts) != 3 {
		return Version{}, false
	}
	for i, p := range parts {
		x, ok := number(p)
		if !ok {
			return Version{}, false
		}
		out.N[i] = x
	}
	if isPre {
		name, build, _ := strings.Cut(pre, ".")
		switch name {
		case "alpha":
			out.Channel = Alpha
		case "beta":
			out.Channel = Beta
		default:
			return Version{}, false
		}
		b, ok := number(build)
		if !ok || b < 1 {
			return Version{}, false
		}
		out.Build = b
	}
	return out, true
}

// compare orders versions: by number first, then Alpha before Beta before
// the finished version of the same number, then by build.
func compare(a, b Version) int {
	for i := range a.N {
		if a.N[i] != b.N[i] {
			return a.N[i] - b.N[i]
		}
	}
	if a.Channel != b.Channel {
		return a.Channel - b.Channel
	}
	return a.Build - b.Build
}

// Newer reports whether version a is newer than version b.
func Newer(a, b string) bool {
	x, ok1 := Parse(a)
	y, ok2 := Parse(b)
	return ok1 && ok2 && compare(x, y) > 0
}

// prefer reports whether, for a PC following channel, version v is the one
// to run rather than version best. (Both are versions that channel may
// run: its own, or a more settled channel's.)
//
// A higher number always wins: an Alpha PC is not left behind when Beta or
// Mainline moves on to the next number. At the same number the finished
// version wins. Short of that the channel's own versions win: someone who
// chooses Alpha is asking for the Alpha builds, and Beta builds of the
// same number are not "newer Alphas", only the same work published
// elsewhere.
func prefer(channel int, v, best Version) bool {
	for i := range v.N {
		if v.N[i] != best.N[i] {
			return v.N[i] > best.N[i]
		}
	}
	if v.Channel != best.Channel {
		switch {
		case v.Channel == Mainline:
			return true
		case best.Channel == Mainline:
			return false
		}
		return v.Channel == channel
	}
	return v.Build > best.Build
}

// Pick returns whichever of two versions a PC following channel should
// run, by the same reckoning as Latest. A version the channel may not run
// at all (an Alpha version, for Beta), or one that cannot be read, loses;
// if neither will do the answer is "".
func Pick(channel int, a, b string) string {
	x, okA := Parse(a)
	y, okB := Parse(b)
	okA, okB = okA && x.Channel >= channel, okB && y.Channel >= channel
	switch {
	case okA && okB:
		if prefer(channel, y, x) {
			return b
		}
		return a
	case okA:
		return a
	case okB:
		return b
	}
	return ""
}

// Allowed reports whether a PC running version from may be moved to version
// to. Moving to something newer is always allowed. Moving back is allowed
// to leave Alpha or Beta for a more settled channel, and between Alpha and
// Beta versions of the same number in either direction (they are the same
// work published in two places, and neither is "older"); never to a
// version from before channels existed, and a Mainline PC is never moved
// back. A PC from before channels existed cannot read an Alpha or Beta
// version at all, so it must reach a current Mainline version first.
func Allowed(from, to string) bool {
	f, ok1 := Parse(from)
	t, ok2 := Parse(to)
	floor, _ := Parse(Floor)
	if !ok1 || !ok2 {
		return false
	}
	if t.Channel != Mainline && compare(f, floor) < 0 {
		return false
	}
	if compare(t, f) > 0 {
		return true
	}
	if t.N == f.N && t.Channel != Mainline && f.Channel != Mainline && t.Channel != f.Channel {
		return true // from one test channel to the other
	}
	return t.Channel > f.Channel && compare(t, floor) >= 0
}

// AssetName is the setup program's file name in a release.
func AssetName(version string) string { return "Deskbridge-Setup-" + version + ".exe" }

// SteamOSAsset is the Steam Deck server's file name in a release. Versions
// that have one carry it beside the setup program, signed in the same way.
const SteamOSAsset = "deskbridge-steamos"

// SteamOSMark follows the version number in what a Steam Deck server says
// its version is, so that a client can tell which kind of update it takes.
const SteamOSMark = " (SteamOS)"

// message is what gets signed: the version and a fingerprint of the setup
// program together, so a genuine but old setup program cannot be passed off
// as a newer version.
func message(version string, installer []byte) []byte {
	sum := sha256.Sum256(installer)
	return []byte("Deskbridge update v1\n" + version + "\n" + hex.EncodeToString(sum[:]) + "\n")
}

// steamOSMessage is the same for the Steam Deck server. The first line
// differs, so a signature made for one kind of program never passes as a
// signature for the other.
func steamOSMessage(version string, program []byte) []byte {
	sum := sha256.Sum256(program)
	return []byte("Deskbridge update v1 for SteamOS\n" + version + "\n" + hex.EncodeToString(sum[:]) + "\n")
}

// SignSteamOS produces the signature file's contents for the Steam Deck
// server.
func SignSteamOS(seed []byte, version string, program []byte) string {
	return base64.StdEncoding.EncodeToString(ed25519.Sign(ed25519.NewKeyFromSeed(seed), steamOSMessage(version, program)))
}

// VerifySteamOS checks that program is the genuine Steam Deck server of
// that version.
func VerifySteamOS(version string, program []byte, signature string) error {
	return verifyMessage(trusted, version, steamOSMessage(version, program), signature)
}

// PiAsset was the file name in a release of the server for a Raspberry Pi
// running RetroPie, and PiMark is what follows the version number in what
// such a server says its version is. That server was withdrawn in
// 1.14.0-alpha.28 and releases no longer have one; these are kept so that
// a client still knows one that is installed for what it is, and tells
// its person that there is no update for it, rather than taking it for
// some other kind of server.
const (
	PiAsset = "deskbridge-pi"
	PiMark  = " (Raspberry Pi)"
)

func piMessage(version string, program []byte) []byte {
	sum := sha256.Sum256(program)
	return []byte("Deskbridge update v1 for Raspberry Pi\n" + version + "\n" + hex.EncodeToString(sum[:]) + "\n")
}

// SignPi produces the signature file's contents for the Raspberry Pi
// server.
func SignPi(seed []byte, version string, program []byte) string {
	return base64.StdEncoding.EncodeToString(ed25519.Sign(ed25519.NewKeyFromSeed(seed), piMessage(version, program)))
}

// VerifyPi checks that program is the genuine Raspberry Pi server of that
// version.
func VerifyPi(version string, program []byte, signature string) error {
	return verifyMessage(trusted, version, piMessage(version, program), signature)
}

// QNAPAsset is the QNAP NAS server's file name in a release, and QNAPMark
// what follows the version number in what such a server says its version
// is. It is a Linux server like the Steam Deck's, built for a QNAP NAS
// showing HD Station (see cmd/deskbridge-steamos's qnap.go); it takes an
// update of its own, signed in its own name.
const (
	QNAPAsset = "deskbridge-qnap"
	QNAPMark  = " (QNAP)"
)

func qnapMessage(version string, program []byte) []byte {
	sum := sha256.Sum256(program)
	return []byte("Deskbridge update v1 for QNAP\n" + version + "\n" + hex.EncodeToString(sum[:]) + "\n")
}

// SignQNAP produces the signature file's contents for the QNAP server.
func SignQNAP(seed []byte, version string, program []byte) string {
	return base64.StdEncoding.EncodeToString(ed25519.Sign(ed25519.NewKeyFromSeed(seed), qnapMessage(version, program)))
}

// VerifyQNAP checks that program is the genuine QNAP server of that
// version.
func VerifyQNAP(version string, program []byte, signature string) error {
	return verifyMessage(trusted, version, qnapMessage(version, program), signature)
}

// BatoceraAsset is the Batocera server's file name in a release, and
// BatoceraMark what follows the version number in what such a server says
// its version is. It is a Linux server for a Raspberry Pi running
// Batocera (see cmd/deskbridge-steamos's batocera.go); it takes an update
// of its own, signed in its own name.
const (
	BatoceraAsset = "deskbridge-batocera"
	BatoceraMark  = " (Batocera)"
)

func batoceraMessage(version string, program []byte) []byte {
	sum := sha256.Sum256(program)
	return []byte("Deskbridge update v1 for Batocera\n" + version + "\n" + hex.EncodeToString(sum[:]) + "\n")
}

// SignBatocera produces the signature file's contents for the Batocera
// server.
func SignBatocera(seed []byte, version string, program []byte) string {
	return base64.StdEncoding.EncodeToString(ed25519.Sign(ed25519.NewKeyFromSeed(seed), batoceraMessage(version, program)))
}

// VerifyBatocera checks that program is the genuine Batocera server of
// that version.
func VerifyBatocera(version string, program []byte, signature string) error {
	return verifyMessage(trusted, version, batoceraMessage(version, program), signature)
}

// KindleAsset is the Kindle server's file name in a release, and
// KindleMark what follows the version number in what such a server says
// its version is. It is a Linux server for a jailbroken Kindle (see
// cmd/deskbridge-steamos's kindle.go); it takes an update of its own,
// signed in its own name.
const (
	KindleAsset = "deskbridge-kindle"
	KindleMark  = " (Kindle)"
)

func kindleMessage(version string, program []byte) []byte {
	sum := sha256.Sum256(program)
	return []byte("Deskbridge update v1 for Kindle\n" + version + "\n" + hex.EncodeToString(sum[:]) + "\n")
}

// SignKindle produces the signature file's contents for the Kindle
// server.
func SignKindle(seed []byte, version string, program []byte) string {
	return base64.StdEncoding.EncodeToString(ed25519.Sign(ed25519.NewKeyFromSeed(seed), kindleMessage(version, program)))
}

// VerifyKindle checks that program is the genuine Kindle server of that
// version.
func VerifyKindle(version string, program []byte, signature string) error {
	return verifyMessage(trusted, version, kindleMessage(version, program), signature)
}

// RelayAsset is the relay's file name in a release: the program that runs
// in the relay's container, for a relay to fetch and restart into (see
// internal/selfupdate).
const RelayAsset = "deskbridge-relay"

// relayMessage is what is signed for the relay. Its first line differs
// from the others', so a signature for one kind of program never passes
// for another.
func relayMessage(version string, program []byte) []byte {
	sum := sha256.Sum256(program)
	return []byte("Deskbridge update v1 for the relay\n" + version + "\n" + hex.EncodeToString(sum[:]) + "\n")
}

// SignRelay produces the signature file's contents for the relay.
func SignRelay(seed []byte, version string, program []byte) string {
	return base64.StdEncoding.EncodeToString(ed25519.Sign(ed25519.NewKeyFromSeed(seed), relayMessage(version, program)))
}

// VerifyRelay checks that program is the genuine relay of that version.
func VerifyRelay(version string, program []byte, signature string) error {
	return verifyMessage(trusted, version, relayMessage(version, program), signature)
}

// Sign produces the signature file's contents. seed is the 32-byte private
// key seed.
func Sign(seed []byte, version string, installer []byte) string {
	return base64.StdEncoding.EncodeToString(ed25519.Sign(ed25519.NewKeyFromSeed(seed), message(version, installer)))
}

var ErrBadSignature = errors.New("the update is not signed by Deskbridge's publisher and was refused")

// Verify checks that installer is the genuine setup program for version.
func Verify(version string, installer []byte, signature string) error {
	return verifyWith(trusted, version, installer, signature)
}

func verifyWith(publicKey, version string, installer []byte, signature string) error {
	return verifyMessage(publicKey, version, message(version, installer), signature)
}

func verifyMessage(publicKey, version string, signed []byte, signature string) error {
	pub, err := base64.StdEncoding.DecodeString(publicKey)
	if err != nil || len(pub) != ed25519.PublicKeySize {
		return errors.New("this build has no update key, so it cannot check updates")
	}
	sig, err := base64.StdEncoding.DecodeString(strings.TrimSpace(signature))
	if err != nil || len(sig) != ed25519.SignatureSize {
		return ErrBadSignature
	}
	if _, ok := Parse(version); !ok || !ed25519.Verify(pub, signed, sig) {
		return ErrBadSignature
	}
	return nil
}

// Release is a published version.
type Release struct {
	Version        string
	installerURL   string
	sigURL         string
	deckURL        string // the Steam Deck server and its signature, if the version has them
	deckSigURL     string
	relayURL       string // the relay and its signature, if the version has them
	relaySigURL    string
	piURL          string // the Raspberry Pi server and its signature, if the version has them
	piSigURL       string
	qnapURL        string // the QNAP server and its signature, if the version has them
	qnapSigURL     string
	batoceraURL    string // the Batocera server and its signature, if the version has them
	batoceraSigURL string
	kindleURL      string // the Kindle server and its signature, if the version has them
	kindleSigURL   string
}

// HasKindle reports whether the version includes a Kindle server.
func (r Release) HasKindle() bool { return r.kindleURL != "" && r.kindleSigURL != "" }

// HasBatocera reports whether the version includes a Batocera server.
func (r Release) HasBatocera() bool { return r.batoceraURL != "" && r.batoceraSigURL != "" }

// HasQNAP reports whether the version includes a QNAP server.
func (r Release) HasQNAP() bool { return r.qnapURL != "" && r.qnapSigURL != "" }

// HasPi reports whether the version includes a Raspberry Pi server.
func (r Release) HasPi() bool { return r.piURL != "" && r.piSigURL != "" }

// HasRelay reports whether the version includes a relay that can be
// fetched.
func (r Release) HasRelay() bool { return r.relayURL != "" && r.relaySigURL != "" }

// HasSteamOS reports whether the version includes a Steam Deck server.
func (r Release) HasSteamOS() bool { return r.deckURL != "" && r.deckSigURL != "" }

var client = &http.Client{Timeout: 5 * time.Minute}

func get(ctx context.Context, url string, limit int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "Deskbridge-updater")
	req.Header.Set("Accept", "application/vnd.github+json, application/octet-stream")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, errNotFound
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GitHub answered %s", resp.Status)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, errors.New("the download is larger than expected")
	}
	return data, nil
}

var errNotFound = errors.New("not found")

// ErrNoRelease means nothing has been published (or the repository is not
// public).
var ErrNoRelease = errors.New("no published version was found")

// releaseDoc is the part of GitHub's description of a release used here.
type releaseDoc struct {
	Tag    string `json:"tag_name"`
	Draft  bool   `json:"draft"`
	Assets []struct {
		Name string `json:"name"`
		URL  string `json:"browser_download_url"`
	} `json:"assets"`
}

func fromDoc(doc releaseDoc) (Release, error) {
	r := Release{Version: strings.TrimPrefix(doc.Tag, "v")}
	if _, ok := Parse(r.Version); !ok || doc.Draft {
		return Release{}, ErrNoRelease
	}
	for _, a := range doc.Assets {
		if !strings.HasPrefix(a.URL, downloadPrefix) {
			continue // only ever download from this project's releases
		}
		switch a.Name {
		case AssetName(r.Version):
			r.installerURL = a.URL
		case AssetName(r.Version) + ".sig":
			r.sigURL = a.URL
		case SteamOSAsset:
			r.deckURL = a.URL
		case SteamOSAsset + ".sig":
			r.deckSigURL = a.URL
		case PiAsset:
			r.piURL = a.URL
		case PiAsset + ".sig":
			r.piSigURL = a.URL
		case QNAPAsset:
			r.qnapURL = a.URL
		case QNAPAsset + ".sig":
			r.qnapSigURL = a.URL
		case BatoceraAsset:
			r.batoceraURL = a.URL
		case BatoceraAsset + ".sig":
			r.batoceraSigURL = a.URL
		case KindleAsset:
			r.kindleURL = a.URL
		case KindleAsset + ".sig":
			r.kindleSigURL = a.URL
		case RelayAsset:
			r.relayURL = a.URL
		case RelayAsset + ".sig":
			r.relaySigURL = a.URL
		}
	}
	if r.installerURL == "" || r.sigURL == "" {
		return Release{}, errors.New("version " + r.Version + " was published without a signed setup program")
	}
	return r, nil
}

func release(ctx context.Context, path string) (Release, error) {
	data, err := get(ctx, apiBase+path, 4<<20)
	if errors.Is(err, errNotFound) {
		return Release{}, ErrNoRelease
	}
	if err != nil {
		return Release{}, err
	}
	var doc releaseDoc
	if err := json.Unmarshal(data, &doc); err != nil {
		return Release{}, errors.New("GitHub's answer could not be read")
	}
	return fromDoc(doc)
}

// Latest returns the published version a PC on the given channel should
// run: the newest Mainline version, or for Beta and Alpha the newest of
// that channel's own, unless a more settled channel has gone further (see
// prefer).
func Latest(ctx context.Context, channel int) (Release, error) {
	if channel >= Mainline {
		// GitHub's "latest" never names an Alpha or Beta version, which
		// are published as pre-releases.
		return release(ctx, "/releases/latest")
	}
	data, err := get(ctx, apiBase+"/releases?per_page=40", 16<<20)
	if errors.Is(err, errNotFound) {
		return Release{}, ErrNoRelease
	}
	if err != nil {
		return Release{}, err
	}
	var docs []releaseDoc
	if err := json.Unmarshal(data, &docs); err != nil {
		return Release{}, errors.New("GitHub's answer could not be read")
	}
	var best Release
	var bestV Version
	found := false
	for _, doc := range docs {
		r, err := fromDoc(doc)
		if err != nil {
			continue
		}
		v, _ := Parse(r.Version)
		if v.Channel < channel {
			continue
		}
		if !found || prefer(channel, v, bestV) {
			best, bestV, found = r, v, true
		}
	}
	if !found {
		return Release{}, ErrNoRelease
	}
	return best, nil
}

// ByVersion returns a particular published version.
func ByVersion(ctx context.Context, version string) (Release, error) {
	return release(ctx, "/releases/tags/v"+version)
}

// Download fetches a release's setup program and signature, and returns them
// only if the signature is good.
func Download(ctx context.Context, r Release) (installer []byte, signature string, err error) {
	sig, err := get(ctx, r.sigURL, 4096)
	if err != nil {
		return nil, "", fmt.Errorf("downloading the signature: %w", err)
	}
	installer, err = get(ctx, r.installerURL, MaxInstaller)
	if err != nil {
		return nil, "", fmt.Errorf("downloading the setup program: %w", err)
	}
	signature = string(bytes.TrimSpace(sig))
	if err := Verify(r.Version, installer, signature); err != nil {
		return nil, "", err
	}
	return installer, signature, nil
}

// DownloadSteamOS fetches a release's Steam Deck server and its signature,
// and checks the one against the other.
func DownloadSteamOS(ctx context.Context, r Release) (program []byte, signature string, err error) {
	if !r.HasSteamOS() {
		return nil, "", errors.New("version " + r.Version + " has no Steam Deck server")
	}
	sig, err := get(ctx, r.deckSigURL, 4096)
	if err != nil {
		return nil, "", fmt.Errorf("downloading the signature: %w", err)
	}
	program, err = get(ctx, r.deckURL, MaxInstaller)
	if err != nil {
		return nil, "", fmt.Errorf("downloading the Steam Deck server: %w", err)
	}
	signature = string(bytes.TrimSpace(sig))
	if err := VerifySteamOS(r.Version, program, signature); err != nil {
		return nil, "", err
	}
	return program, signature, nil
}

// DownloadRelay fetches a release's relay and its signature, and checks
// the one against the other.
func DownloadRelay(ctx context.Context, r Release) (program []byte, err error) {
	if !r.HasRelay() {
		return nil, errors.New("version " + r.Version + " has no relay to fetch")
	}
	sig, err := get(ctx, r.relaySigURL, 4096)
	if err != nil {
		return nil, fmt.Errorf("downloading the signature: %w", err)
	}
	program, err = get(ctx, r.relayURL, MaxInstaller)
	if err != nil {
		return nil, fmt.Errorf("downloading the relay: %w", err)
	}
	if err := VerifyRelay(r.Version, program, string(bytes.TrimSpace(sig))); err != nil {
		return nil, err
	}
	return program, nil
}

// DownloadBatocera fetches a release's Batocera server and its signature,
// and checks the one against the other.
func DownloadBatocera(ctx context.Context, r Release) (program []byte, signature string, err error) {
	if !r.HasBatocera() {
		return nil, "", errors.New("version " + r.Version + " has no Batocera server")
	}
	sig, err := get(ctx, r.batoceraSigURL, 4096)
	if err != nil {
		return nil, "", fmt.Errorf("downloading the signature: %w", err)
	}
	program, err = get(ctx, r.batoceraURL, MaxInstaller)
	if err != nil {
		return nil, "", fmt.Errorf("downloading the Batocera server: %w", err)
	}
	signature = string(bytes.TrimSpace(sig))
	if err := VerifyBatocera(r.Version, program, signature); err != nil {
		return nil, "", err
	}
	return program, signature, nil
}

// DownloadKindle fetches a release's Kindle server and its signature,
// and checks the one against the other.
func DownloadKindle(ctx context.Context, r Release) (program []byte, signature string, err error) {
	if !r.HasKindle() {
		return nil, "", errors.New("version " + r.Version + " has no Kindle server")
	}
	sig, err := get(ctx, r.kindleSigURL, 4096)
	if err != nil {
		return nil, "", fmt.Errorf("downloading the signature: %w", err)
	}
	program, err = get(ctx, r.kindleURL, MaxInstaller)
	if err != nil {
		return nil, "", fmt.Errorf("downloading the Kindle server: %w", err)
	}
	signature = string(bytes.TrimSpace(sig))
	if err := VerifyKindle(r.Version, program, signature); err != nil {
		return nil, "", err
	}
	return program, signature, nil
}

// DownloadQNAP fetches a release's QNAP server and its signature, and
// checks the one against the other.
func DownloadQNAP(ctx context.Context, r Release) (program []byte, signature string, err error) {
	if !r.HasQNAP() {
		return nil, "", errors.New("version " + r.Version + " has no QNAP server")
	}
	sig, err := get(ctx, r.qnapSigURL, 4096)
	if err != nil {
		return nil, "", fmt.Errorf("downloading the signature: %w", err)
	}
	program, err = get(ctx, r.qnapURL, MaxInstaller)
	if err != nil {
		return nil, "", fmt.Errorf("downloading the QNAP server: %w", err)
	}
	signature = string(bytes.TrimSpace(sig))
	if err := VerifyQNAP(r.Version, program, signature); err != nil {
		return nil, "", err
	}
	return program, signature, nil
}

// DownloadPi fetches a release's Raspberry Pi server and its signature,
// and checks the one against the other.
func DownloadPi(ctx context.Context, r Release) (program []byte, signature string, err error) {
	if !r.HasPi() {
		return nil, "", errors.New("version " + r.Version + " has no Raspberry Pi server")
	}
	sig, err := get(ctx, r.piSigURL, 4096)
	if err != nil {
		return nil, "", fmt.Errorf("downloading the signature: %w", err)
	}
	program, err = get(ctx, r.piURL, MaxInstaller)
	if err != nil {
		return nil, "", fmt.Errorf("downloading the Raspberry Pi server: %w", err)
	}
	signature = string(bytes.TrimSpace(sig))
	if err := VerifyPi(r.Version, program, signature); err != nil {
		return nil, "", err
	}
	return program, signature, nil
}
