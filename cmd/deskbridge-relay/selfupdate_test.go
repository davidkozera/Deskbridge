//go:build linux

package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"deskbridge/internal/relay"
	"deskbridge/internal/update"
)

// The relay program itself, updating itself: built here in two versions
// (as test builds, which can be pointed at a stand-in for GitHub and told
// to trust a throwaway key: see internal/update's seam_test_build.go),
// started, and watched. Run by hand or by a script (it builds programs
// and starts processes): set DESKBRIDGE_TEST_SELFUPDATE=1.

const (
	relayKey = "0123456789abcdef-test-key"
	vOlder   = "1.14.0-alpha.89"
	vOld     = "1.14.0-alpha.90"
	vNew     = "1.14.0-alpha.91"
	vForged  = "1.14.0-alpha.92"
)

type world struct {
	t        *testing.T
	dir      string
	github   *httptest.Server
	pub      string
	mu       sync.Mutex
	releases map[string]map[string][]byte // version -> asset name -> contents
	listed   []string                     // versions, newest first, as GitHub lists them
}

func build(t *testing.T, dir, version string) []byte {
	t.Helper()
	out := filepath.Join(dir, "relay-"+version)
	cmd := exec.Command("go", "build", "-tags", "deskbridgetest", "-ldflags", "-X deskbridge/internal/proto.Version="+version, "-o", out, ".")
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("building version %s: %v\n%s", version, err, b)
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func newWorld(t *testing.T) *world {
	if os.Getenv("DESKBRIDGE_TEST_SELFUPDATE") == "" {
		t.Skip("builds programs and starts processes: set DESKBRIDGE_TEST_SELFUPDATE=1 to run")
	}
	w := &world{t: t, dir: t.TempDir(), releases: map[string]map[string][]byte{}}
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	_, other, _ := ed25519.GenerateKey(rand.Reader)
	w.pub = base64.StdEncoding.EncodeToString(pub)
	for _, v := range []string{vOlder, vOld, vNew, vForged} {
		program := build(t, w.dir, v)
		seed := priv.Seed()
		if v == vForged {
			seed = other.Seed() // signed, but not by the key the relays trust
		}
		w.releases[v] = map[string][]byte{
			update.RelayAsset:          program,
			update.RelayAsset + ".sig": []byte(update.SignRelay(seed, v, program) + "\n"),
			// (A release is not one without a setup program; never fetched here.)
			update.AssetName(v):          []byte("setup"),
			update.AssetName(v) + ".sig": []byte("sig"),
		}
	}
	w.github = httptest.NewServer(http.HandlerFunc(w.serve))
	t.Cleanup(w.github.Close)
	return w
}

func (w *world) doc(version string) map[string]any {
	var assets []map[string]string
	for name := range w.releases[version] {
		assets = append(assets, map[string]string{"name": name, "browser_download_url": w.github.URL + "/dl/v" + version + "/" + name})
	}
	return map[string]any{"tag_name": "v" + version, "draft": false, "assets": assets}
}

func (w *world) serve(rw http.ResponseWriter, r *http.Request) {
	w.mu.Lock()
	defer w.mu.Unlock()
	switch {
	case r.URL.Path == "/api/releases":
		var docs []map[string]any
		for _, v := range w.listed {
			docs = append(docs, w.doc(v))
		}
		json.NewEncoder(rw).Encode(docs)
	case strings.HasPrefix(r.URL.Path, "/api/releases/tags/v"):
		v := strings.TrimPrefix(r.URL.Path, "/api/releases/tags/v")
		listed := false
		for _, l := range w.listed {
			listed = listed || l == v
		}
		if !listed {
			http.NotFound(rw, r)
			return
		}
		json.NewEncoder(rw).Encode(w.doc(v))
	case strings.HasPrefix(r.URL.Path, "/dl/v"):
		parts := strings.SplitN(strings.TrimPrefix(r.URL.Path, "/dl/v"), "/", 2)
		if len(parts) == 2 && w.releases[parts[0]][parts[1]] != nil {
			rw.Write(w.releases[parts[0]][parts[1]])
			return
		}
		http.NotFound(rw, r)
	default:
		http.NotFound(rw, r)
	}
}

func (w *world) publish(versions ...string) {
	w.mu.Lock()
	w.listed = versions
	w.mu.Unlock()
}

func freePort(t *testing.T, network string) int {
	t.Helper()
	if network == "udp" {
		c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		return c.LocalAddr().(*net.UDPAddr).Port
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

// start runs a relay program of the given version, with more environment
// if wanted, and returns its address.
func (w *world) start(version string, env ...string) (address string, cmd *exec.Cmd, logs *strings.Builder) {
	w.t.Helper()
	port := freePort(w.t, "tcp")
	cmd = exec.Command(filepath.Join(w.dir, "relay-"+version))
	cmd.Env = append([]string{
		"DESKBRIDGE_RELAY_KEY=" + relayKey, fmt.Sprintf("PORT=%d", port),
		"DESKBRIDGE_TEST_UPDATE_API=" + w.github.URL + "/api",
		"DESKBRIDGE_TEST_UPDATE_DOWNLOADS=" + w.github.URL + "/dl/",
		"DESKBRIDGE_TEST_UPDATE_KEY=" + w.pub,
	}, env...)
	logs = &strings.Builder{}
	var mu sync.Mutex
	cmd.Stderr = writer(func(p []byte) { mu.Lock(); logs.Write(p); mu.Unlock() })
	if err := cmd.Start(); err != nil {
		w.t.Fatal(err)
	}
	w.t.Cleanup(func() {
		cmd.Process.Kill()
		cmd.Wait()
		if w.t.Failed() {
			mu.Lock()
			w.t.Logf("the log of the relay started as %s:\n%s", version, logs.String())
			mu.Unlock()
		}
	})
	return fmt.Sprintf("http://127.0.0.1:%d", port), cmd, logs
}

type writer func([]byte)

func (f writer) Write(p []byte) (int, error) { f(p); return len(p), nil }

// status asks a relay how it is, waiting for it to be there.
func status(t *testing.T, address string, until func(map[string]string) bool, within time.Duration) map[string]string {
	t.Helper()
	var st map[string]string
	var err error
	for deadline := time.Now().Add(within); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		st, err = relay.Status(ctx, address, relayKey)
		cancel()
		if err == nil && until(st) {
			return st
		}
	}
	t.Fatalf("the relay at %s never got there: last said %v (%v)", address, st, err)
	return nil
}

func is(version string) func(map[string]string) bool {
	return func(st map[string]string) bool { return st["version"] == version }
}

// Started as an old version with a newer one published for its channel,
// the relay becomes the newer one before it begins work; told not to
// look, it stays what it is.
func TestBecomesNewestAtStart(t *testing.T) {
	w := newWorld(t)
	w.publish(vNew, vOld, vOlder)
	address, cmd, _ := w.start(vOld)
	st := status(t, address, is(vNew), 15*time.Second)
	t.Logf("started as %s, and is %s (same process, number %d); it says of the update: %q", vOld, st["version"], cmd.Process.Pid, st["update"])
	if st["autoupdate"] != "1" {
		t.Errorf("says autoupdate %q", st["autoupdate"])
	}

	stay, _, _ := w.start(vOld, "DESKBRIDGE_RELAY_AUTOUPDATE=0")
	st = status(t, stay, is(vOld), 10*time.Second)
	time.Sleep(time.Second)
	if st = status(t, stay, is(vOld), 2*time.Second); st["autoupdate"] != "0" {
		t.Errorf("told not to look, it says autoupdate %q", st["autoupdate"])
	}
	// Nothing published that it can use: it starts as it is.
	w.publish(vOlder)
	alone, _, _ := w.start(vOld)
	status(t, alone, is(vOld), 10*time.Second)
}

// Told by someone with its key to move to a version, a running relay
// does: everyone connected is told goodbye, the server waiting there
// comes back to the new one within seconds, and its UDP hop, a second
// program elsewhere, moves too. What is not signed by the trusted key,
// or is older, is refused and nothing changes.
func TestMovesWhenTold(t *testing.T) {
	w := newWorld(t)
	w.publish(vOld, vOlder) // nothing newer yet
	hopPort := freePort(t, "udp")
	hopAt := fmt.Sprintf("127.0.0.1:%d", hopPort)
	_, _, hopLogs := w.start(vOld, fmt.Sprintf("DESKBRIDGE_RELAY_UDP_LISTEN=%d", hopPort))
	address, cmd, _ := w.start(vOld, "DESKBRIDGE_RELAY_UDP="+hopAt)
	st := status(t, address, func(st map[string]string) bool { return st["version"] == vOld && st["hopversion"] == vOld }, 10*time.Second)
	t.Logf("relay %s with its hop %s", st["version"], st["hopversion"])

	// A server waiting at the relay, as a PC would be.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ups := make(chan bool, 32)
	go relay.Listen(ctx, address, relayKey, relay.NewID(), func(nc net.Conn) { nc.Close() }, func(connected bool, _ string) { ups <- connected })
	if !<-ups {
		t.Fatal("the server did not reach the relay")
	}

	tell := func(version string) string {
		c, done := context.WithTimeout(context.Background(), 5*time.Second)
		defer done()
		said, err := relay.Update(c, address, relayKey, version)
		if err != nil {
			t.Fatalf("telling the relay to move to %s: %v", version, err)
		}
		return said
	}
	// Not published: stays.
	if said := tell(vNew); said != "started" {
		t.Fatalf("the relay said %q", said)
	}
	st = status(t, address, func(st map[string]string) bool { return strings.Contains(st["update"], "not updated") }, 10*time.Second)
	t.Logf("a version that is not published: %q", st["update"])
	// Older: refused.
	tell(vOlder)
	st = status(t, address, func(st map[string]string) bool { return strings.Contains(st["update"], "cannot be replaced") }, 10*time.Second)
	t.Logf("an older version: %q", st["update"])
	// Signed by someone else: refused.
	w.publish(vForged, vNew, vOld, vOlder)
	tell(vForged)
	st = status(t, address, func(st map[string]string) bool { return strings.Contains(st["update"], "not signed") }, 10*time.Second)
	t.Logf("a version signed with another key: %q", st["update"])
	if st["version"] != vOld {
		t.Fatalf("after three refusals the relay is version %s", st["version"])
	}
	select {
	case up := <-ups:
		t.Fatalf("the waiting server was disturbed by refused updates (connected: %v)", up)
	default:
	}
	// Wrong key: not even heard.
	c, done := context.WithTimeout(context.Background(), 5*time.Second)
	if _, err := relay.Update(c, address, "not-the-key-at-all-no", vNew); err == nil {
		t.Fatal("told to update by someone without the key")
	}
	done()

	// The real thing.
	began := time.Now()
	tell(vNew)
	if up := <-ups; up {
		t.Fatal("the waiting server was not told goodbye")
	}
	gone := time.Since(began)
	back := time.Duration(0)
	for back == 0 {
		select {
		case up := <-ups:
			if up {
				back = time.Since(began)
			}
		case <-time.After(15 * time.Second):
			t.Fatal("the waiting server never got back to the relay")
		}
	}
	st = status(t, address, func(st map[string]string) bool { return st["version"] == vNew && st["hopversion"] == vNew }, 20*time.Second)
	t.Logf("told to move to %s: the waiting server was told goodbye after %v and was back after %v; relay %s, hop %s (relay process number %d throughout)",
		vNew, gone.Round(10*time.Millisecond), back.Round(10*time.Millisecond), st["version"], st["hopversion"], cmd.Process.Pid)
	if back > 8*time.Second {
		t.Errorf("the waiting server took %v to be back", back)
	}
	if !strings.Contains(hopLogs.String(), "told by the relay to update") {
		t.Error("the hop's log does not show it being told")
	}
	// Told again: nothing to do, and nobody disturbed.
	tell(vNew)
	status(t, address, func(st map[string]string) bool { return strings.Contains(st["update"], "already version") }, 10*time.Second)
	select {
	case up := <-ups:
		t.Fatalf("the waiting server was disturbed by an update to the version already running (connected: %v)", up)
	case <-time.After(500 * time.Millisecond):
	}
}
