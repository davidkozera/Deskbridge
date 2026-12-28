// Command deskbridge-relay lets Deskbridge servers and clients that can only
// make outgoing connections meet across the internet (see internal/relay).
//
// It is a small web server. Run it somewhere both ends can reach over
// HTTPS, such as a hosted container behind the host's HTTPS front door:
//
//	DESKBRIDGE_RELAY_KEY=<a long random key>  who may use the relay
//	PORT=8080                                 where to listen (plain HTTP;
//	                                          the host adds HTTPS)
//
// It keeps nothing on disk and never sees inside a session.
//
// The same program can also be the relay's UDP hop (see internal/hop),
// which passes UDP packets between a client and a server that cannot
// reach each other directly. A host that gives web traffic a front door
// usually cannot take UDP, so the hop is as a rule a second copy of this
// program running somewhere that can, with the same key:
//
//	DESKBRIDGE_RELAY_UDP_LISTEN=47700         be a hop, on this UDP port
//
// and the relay proper is told where that is, so that it can tell the
// servers that connect to it:
//
//	DESKBRIDGE_RELAY_UDP=<name or address>:47700
//
// When its host stops it (to update it, or to move it), it says goodbye
// on every connection first, so that both ends of every session start
// again at once with whatever takes its place.
//
// It keeps itself up to date (see internal/selfupdate): each time it
// starts it looks for the newest version of the channel it was made for
// and becomes that before it begins work, and a client that holds its
// key can tell it to move to a version there and then. To have it stay
// the version its image holds:
//
//	DESKBRIDGE_RELAY_AUTOUPDATE=0             do not look at start
package main

import (
	"context"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"deskbridge/internal/hop"
	"deskbridge/internal/proto"
	"deskbridge/internal/relay"
	"deskbridge/internal/selfupdate"
	"deskbridge/internal/update"
)

func main() {
	log.SetFlags(log.LstdFlags | log.LUTC)
	if len(os.Args) == 2 && os.Args[1] == selfupdate.CheckArg {
		os.Exit(selfCheck())
	}
	key := os.Getenv("DESKBRIDGE_RELAY_KEY")
	if len(key) < relay.MinKey {
		log.Fatalf("Set DESKBRIDGE_RELAY_KEY to a long random key (%d characters or more).", relay.MinKey)
	}
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	s := relay.NewServer(key)
	s.Log = log.Printf

	// Keeping itself up to date. First, before any work is taken on: the
	// newest version for this one's channel, if this is not it.
	up := &selfupdate.Updater{Current: proto.Version, Log: log.Printf}
	up.Before = func() {
		n := s.Shutdown()
		log.Printf("update: said goodbye on %d connections", n)
		time.Sleep(300 * time.Millisecond) // for the goodbyes to leave
	}
	auto := os.Getenv("DESKBRIDGE_RELAY_AUTOUPDATE") != "0"
	if _, released := update.Parse(proto.Version); !released {
		auto = false // a development build stays what it is
	}
	if auto {
		ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
		up.Newest(ctx) // returns only if there was nothing to do, or it could not be done
		cancel()
	}
	// And when told to. (Its UDP hop, if it has one elsewhere, is told
	// the same first: its connections ride out the few seconds it takes.)
	moveTo := func(version string) {
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
		defer cancel()
		if version == "" {
			up.Newest(ctx)
		} else {
			up.To(ctx, version)
		}
	}

	// The UDP hop, if this copy is to be one.
	var hopping *hop.Hop
	if v := strings.TrimSpace(os.Getenv("DESKBRIDGE_RELAY_UDP_LISTEN")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 || n > 65535 {
			log.Fatalf("DESKBRIDGE_RELAY_UDP_LISTEN should be a UDP port, such as %d.", hop.DefaultPort)
		}
		conn, err := net.ListenUDP("udp", &net.UDPAddr{Port: n})
		if err != nil {
			log.Fatalf("The UDP hop could not listen on port %d: %v", n, err)
		}
		conn.SetReadBuffer(4 << 20)
		conn.SetWriteBuffer(4 << 20)
		hopping = hop.New(conn, key)
		hopping.Version = proto.Version
		hopping.OnUpdate = func(version string) {
			log.Printf("UDP hop: told by the relay to update")
			moveTo(version)
		}
		go func() { log.Fatal("the UDP hop stopped: ", hopping.Serve()) }()
		go func() { // a line now and then while it is in use
			last := hop.Counts{}
			for {
				time.Sleep(5 * time.Minute)
				if now := hopping.Counts(); now.Passed != last.Passed || now.Sessions != last.Sessions {
					log.Printf("UDP hop: %d sessions now; %d packets (%d MB) passed and %d dropped since it began",
						now.Sessions, now.Passed, now.Bytes>>20, now.Dropped)
					last = now
				}
			}
		}()
		log.Printf("Deskbridge UDP hop %s listening on UDP port %d", proto.Version, n)
	}
	// Where the hop is, for the servers that connect here to be told.
	if v := strings.TrimSpace(os.Getenv("DESKBRIDGE_RELAY_UDP")); v != "" {
		if _, _, err := net.SplitHostPort(v); err != nil || len(v) > 260 || strings.ContainsAny(v, " \t\r\n") {
			log.Fatalf("DESKBRIDGE_RELAY_UDP should be the hop's name or address and its port, such as hop.example.net:%d.", hop.DefaultPort)
		}
		s.UDP = v
		log.Printf("Servers will be told the UDP hop is at %s", v)
	}
	s.Update = func(version string) string {
		if _, ok := update.Parse(version); version != "" && !ok {
			return "refused: that is not a version"
		}
		if _, released := update.Parse(proto.Version); !released {
			return "refused: a development build does not update itself"
		}
		if s.UDP != "" && hopping == nil {
			if err := hop.Tell(s.UDP, key, version); err != nil {
				log.Printf("update: the UDP hop could not be told: %v", err)
			}
		}
		go moveTo(version)
		return "started"
	}
	var hopMu sync.Mutex
	hopSaid, hopAsked := "", time.Time{}
	s.Extra = func() string {
		text := "version " + proto.Version + "\n" + throttling()
		if st := up.State(); st != "" {
			text += "update " + st + "\n"
		}
		if auto {
			text += "autoupdate 1\n"
		} else {
			text += "autoupdate 0\n"
		}
		// The hop's version: its own if it runs here, asked for (not
		// more than every so often) if it runs elsewhere.
		switch {
		case hopping != nil:
			text += "hopversion " + proto.Version + "\n"
		case s.UDP != "":
			hopMu.Lock()
			if time.Since(hopAsked) > 15*time.Second {
				ctx, cancel := context.WithTimeout(context.Background(), 2500*time.Millisecond)
				v, err := hop.Ask(ctx, s.UDP, key)
				cancel()
				if err != nil {
					v = "?"
				}
				hopSaid, hopAsked = v, time.Now()
			}
			text += "hopversion " + hopSaid + "\n"
			hopMu.Unlock()
		}
		if hopping != nil {
			n := hopping.Counts()
			text += fmt.Sprintf("hopsessions %d\nhoppassed %d\nhopbytes %d\n", n.Sessions, n.Passed, n.Bytes)
		}
		return text
	}

	web := &http.Server{
		Addr:              ":" + port,
		Handler:           s,
		ReadHeaderTimeout: 15 * time.Second,
		MaxHeaderBytes:    16 << 10,
	}
	// Told to stop: say goodbye to everyone first.
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGTERM, syscall.SIGINT)
	go func() {
		sig := <-stop
		n := s.Shutdown()
		log.Printf("Told to stop (%v): said goodbye on %d connections", sig, n)
		time.Sleep(500 * time.Millisecond) // for the goodbyes to leave
		os.Exit(0)
	}()
	log.Printf("Deskbridge relay %s listening on port %s", proto.Version, port)
	log.Fatal(web.ListenAndServe())
}

// throttling says how often the host has held this program back for
// using more processor than it is allowed (a container's limit), from
// what Linux keeps count of. On a host that keeps no such count it says
// nothing.
func throttling() string {
	for _, path := range []string{"/sys/fs/cgroup/cpu.stat", "/sys/fs/cgroup/cpu/cpu.stat", "/sys/fs/cgroup/cpu,cpuacct/cpu.stat"} {
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var periods, throttled, ms int64
		found := false
		for _, line := range strings.Split(string(data), "\n") {
			k, v, ok := strings.Cut(strings.TrimSpace(line), " ")
			n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
			if !ok || err != nil {
				continue
			}
			switch k {
			case "nr_periods":
				periods, found = n, true
			case "nr_throttled":
				throttled = n
			case "throttled_usec":
				ms = n / 1000
			case "throttled_time": // the older layout counts in nanoseconds
				ms = n / 1000000
			}
		}
		if found {
			return fmt.Sprintf("periods %d\nthrottled %d\nthrottledms %d\n", periods, throttled, ms)
		}
	}
	return ""
}

// selfCheck is what the program does when run to be tried out before a
// relay becomes it (see internal/selfupdate): it starts a relay on this
// machine alone, asks it the one thing anyone may ask, and if the answer
// is right says "ok" and its version.
func selfCheck() int {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		fmt.Println("could not listen:", err)
		return 1
	}
	defer ln.Close()
	go http.Serve(ln, relay.NewServer("a-key-for-the-self-check-only"))
	c := &http.Client{Timeout: 5 * time.Second}
	resp, err := c.Get("http://" + ln.Addr().String() + "/")
	if err != nil {
		fmt.Println("did not answer itself:", err)
		return 1
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 200))
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(string(body), "Deskbridge relay") {
		fmt.Println("answered itself wrongly")
		return 1
	}
	fmt.Println("ok " + proto.Version)
	return 0
}
