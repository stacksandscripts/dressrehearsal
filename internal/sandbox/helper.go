package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/stacksandscripts/dressrehearsal/internal/copier"
	"github.com/stacksandscripts/dressrehearsal/internal/docker"
)

// Commands this program only gives to itself.
const (
	cmdListen  = "__listen"
	cmdProbe   = "__probe"
	cmdReap    = "__reap"
	cmdScan    = "__scan"
	cmdCopy    = "__copy"
	cmdSame    = "__same_postgres"
	cmdTables  = "__tables"
	cmdSpecial = "__special_files"
	cmdGet     = "__get"
	cmdPages   = "__pages"
	cmdRoom    = "__room"
)

const (
	helperPort  = "7777"
	dialTimeout = 2 * time.Second
	listenFor   = 10 * time.Minute // stops by itself if nothing else stops it
)

// probeResult is what the probe saw from inside a network.
type probeResult struct {
	Reached      []string // targets that answered in any way, even by refusing
	DefaultRoute bool     // there is a way out of the network
	Resolved     bool     // a public name could be looked up
}

// Internal runs one of the program's internal commands, if args asks for one.
func Internal(args []string, stdin io.Reader, stdout io.Writer) (code int, handled bool) {
	if len(args) == 0 {
		return 0, false
	}
	switch args[0] {
	case cmdListen:
		l, err := net.Listen("tcp", ":"+helperPort)
		if err != nil {
			return 1, true
		}
		time.AfterFunc(listenFor, func() { os.Exit(0) })
		accept(l)
		return 1, true
	case cmdProbe:
		if json.NewEncoder(stdout).Encode(probe(args[1:])) != nil {
			return 1, true
		}
		return 0, true
	case cmdScan, cmdCopy, cmdSame, cmdTables, cmdSpecial, cmdGet, cmdPages, cmdRoom:
		var res helperResult
		var err error
		switch args[0] {
		case cmdScan:
			var opt copier.Options
			if err = decode(args, &opt); err == nil {
				res.Report, err = copier.Scan(liveDir, copyDir, opt)
			}
		case cmdCopy:
			var opt copier.Options
			if err = decode(args, &opt); err == nil {
				err = copier.Copy(liveDir, copyDir, opt)
			}
		case cmdTables:
			var databases []string
			if err = decode(args, &databases); err == nil {
				res.Tables, err = copier.Tables(copyDir, databases)
			}
		case cmdSpecial:
			res.Report.Skipped, err = copier.SpecialFiles(liveDir)
		case cmdGet:
			var get Get
			if err = decode(args, &get); err == nil {
				err = get.do()
			}
		case cmdPages:
			var addresses []string
			if err = decode(args, &addresses); err == nil {
				res.Pages = pageStatuses(addresses)
			}
		case cmdRoom:
			res.Report.DiskFree, res.Report.DiskTotal, err = copier.Room(copyDir)
		case cmdSame:
			var folder string
			if err = decode(args, &folder); err == nil {
				err = copier.SamePostgres(liveDir, copyDir, folder)
			}
		}
		if err != nil {
			res.Error = err.Error()
		}
		if json.NewEncoder(stdout).Encode(res) != nil {
			return 1, true
		}
		return 0, true
	case cmdReap:
		if len(args) != 2 {
			return 1, true
		}
		return reap(docker.CLI{}, args[1], stdin), true
	}
	return 0, false
}

func decode(args []string, into any) error {
	if len(args) != 2 {
		return errors.New("wrong number of arguments")
	}
	return json.Unmarshal([]byte(args[1]), into)
}

func accept(l net.Listener) {
	for {
		c, err := l.Accept()
		if err != nil {
			return
		}
		c.Close()
	}
}

func probe(targets []string) probeResult {
	var res probeResult
	var mu sync.Mutex
	var wg sync.WaitGroup
	own, _ := net.InterfaceAddrs()
	for _, t := range targets {
		if isOwn(t, own) {
			continue // reaching ourselves says nothing about the outside
		}
		wg.Go(func() {
			if answers(t) {
				mu.Lock()
				res.Reached = append(res.Reached, t)
				mu.Unlock()
			}
		})
	}
	wg.Go(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*dialTimeout)
		defer cancel()
		addrs, _ := net.DefaultResolver.LookupHost(ctx, "example.com")
		mu.Lock()
		res.Resolved = len(addrs) > 0
		mu.Unlock()
	})
	wg.Wait()

	// If these can't be read, assume the worst.
	v4, err4 := os.ReadFile("/proc/net/route")
	v6, err6 := os.ReadFile("/proc/net/ipv6_route")
	res.DefaultRoute = err4 != nil || (err6 != nil && !errors.Is(err6, os.ErrNotExist)) ||
		defaultRoute(string(v4), string(v6))
	return res
}

func isOwn(target string, own []net.Addr) bool {
	host, _, err := net.SplitHostPort(target)
	return err == nil && slices.ContainsFunc(own, func(a net.Addr) bool {
		n, ok := a.(*net.IPNet)
		return ok && n.IP.String() == host
	})
}

// answers reports whether anything at the address responded. A refused
// connection counts: it means the packet got there.
func answers(target string) bool {
	c, err := net.DialTimeout("tcp", target, dialTimeout)
	if err == nil {
		c.Close()
		return true
	}
	return errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.ECONNRESET)
}

// defaultRoute reads the kernel's routing tables. Linux lists an unusable IPv6
// default route on the loopback device in every container, which doesn't count.
func defaultRoute(v4, v6 string) bool {
	for line := range strings.Lines(v4) {
		if f := strings.Fields(line); len(f) >= 8 && f[1] == "00000000" && f[7] == "00000000" {
			return true
		}
	}
	for line := range strings.Lines(v6) {
		f := strings.Fields(line)
		if len(f) >= 10 && f[0] == strings.Repeat("0", 32) && f[1] == "00" && f[9] != "lo" {
			return true
		}
	}
	return false
}

func (r probeResult) String() string {
	return fmt.Sprintf("reached %v, default route %v, resolved names %v", r.Reached, r.DefaultRoute, r.Resolved)
}
