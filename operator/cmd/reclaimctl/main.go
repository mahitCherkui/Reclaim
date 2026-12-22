// reclaimctl talks to one agent directly, for troubleshooting.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strconv"
	"time"

	"github.com/mahitCherkui/reclaim/operator/internal/agent"
)

const usage = `usage: reclaimctl [-addr host:port] [-tls-dir dir] <command>

  stats                print one reading
  purge                return unused allocator pages to the kernel
  watch [watermark]    stream usage; the watermark is in MiB
`

func mib(v int64) string { return fmt.Sprintf("%.1f MiB", float64(v)/(1<<20)) }

func run() error {
	addr := flag.String("addr", "127.0.0.1:9443", "agent address")
	tlsDir := flag.String("tls-dir", "", "directory with ca.crt, tls.crt and tls.key; empty means no TLS")
	flag.Usage = func() { fmt.Fprint(os.Stderr, usage) }
	flag.Parse()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	c, err := agent.NewDialer(*tlsDir)(*addr)
	if err != nil {
		return err
	}
	defer c.Close()
	switch flag.Arg(0) {
	case "stats":
		s, err := c.Stats(ctx)
		if err != nil {
			return err
		}
		fmt.Printf("usage        %s\nlimit        %s\nneeded       %s\nreclaimable  %s\npage cache   %s\nallocated    %s\nprocesses    %d\noom kills    %d\n",
			mib(s.Current), mib(s.Limit), mib(s.Needed()), mib(s.Reclaimable), mib(s.InactiveFile), mib(s.Allocated), s.Processes, s.OOMKills)
	case "purge":
		r, err := c.Purge(ctx, "ctl-"+strconv.FormatInt(time.Now().UnixNano(), 36))
		if err != nil {
			return err
		}
		fmt.Printf("freed %s in %s\n", mib(r.Freed()), r.Duration)
	case "watch":
		mark, _ := strconv.ParseInt(flag.Arg(1), 10, 64)
		return c.Watch(ctx, mark<<20, func(e agent.Event) {
			fmt.Printf("%s usage %s above=%v\n", time.Now().Format("15:04:05.000"), mib(e.Current), e.Above)
		})
	default:
		flag.Usage()
		os.Exit(2)
	}
	return nil
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "reclaimctl:", err)
		os.Exit(1)
	}
}
