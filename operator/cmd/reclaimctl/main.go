// reclaimctl attaches Reclaim to manifests, shows what the policies of a cluster do, and talks to single agents for troubleshooting.
package main

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"time"

	"github.com/mahitCherkui/reclaim/operator/internal/agent"
)

const usage = `usage: reclaimctl [flags] <command>

On a manifest, without a cluster:

  inject -image IMAGE [-f FILE] [-container NAME] [-name WORKLOAD] [-port PORT]
                       add the library and the sidecar; reads standard input without -f, writes standard output

  simulate [flags]     replay a workload and compare policies in a model; -h lists the flags

Through the Kubernetes API, with your kubeconfig (-kubeconfig, -context, -n namespace, -A for all):

  status               each pod's size, what is saved, or in Observe mode could be, and why it waits
  explain [POD]        the last decision about each pod and the evidence for it

Directly to one agent (-addr host:port, -tls-dir dir):

  stats                print one reading
  purge                return unused allocator pages to the kernel
  watch [watermark]    stream usage; the watermark is in MiB
  bench [n]            time n readings (default 1000)
`

func mib(v int64) string { return fmt.Sprintf("%.1f MiB", float64(v)/(1<<20)) }

func run() error {
	addr := flag.String("addr", "127.0.0.1:9443", "agent address")
	tlsDir := flag.String("tls-dir", "", "directory with ca.crt, tls.crt and tls.key; empty means no TLS")
	namespace := flag.String("n", "default", "namespace, for status and explain")
	kubeContext := flag.String("context", "", "kubeconfig context, for status and explain")
	all := flag.Bool("A", false, "every namespace, for status and explain")
	flag.Usage = func() { fmt.Fprint(os.Stderr, usage) }
	flag.Parse()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if flag.Arg(0) == "inject" {
		return inject(flag.Args()[1:], os.Stdin, os.Stdout, os.Stderr)
	}
	if flag.Arg(0) == "simulate" {
		return simulate(ctx, flag.Args()[1:], os.Stdout)
	}
	if flag.Arg(0) == "status" || flag.Arg(0) == "explain" {
		if *all {
			*namespace = ""
		}
		policies, err := readPolicies(ctx, *kubeContext, *namespace)
		if err != nil {
			return err
		}
		if flag.Arg(0) == "explain" {
			return printExplain(os.Stdout, policies, flag.Arg(1), time.Now())
		}
		return printStatus(os.Stdout, policies, time.Now())
	}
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
		return c.Watch(ctx, agent.Watch{Watermark: mark << 20}, func(e agent.Event) {
			fmt.Printf("%s usage %s above=%v\n", time.Now().Format("15:04:05.000"), mib(e.Current), e.Above)
		})
	case "bench":
		n, err := strconv.Atoi(cmp.Or(flag.Arg(1), "1000"))
		if err != nil || n < 1 {
			return errors.New("bench needs a positive number")
		}
		took := make([]int64, n)
		for i := range took {
			start := time.Now()
			if _, err := c.Stats(ctx); err != nil {
				return err
			}
			took[i] = time.Since(start).Microseconds()
		}
		slices.Sort(took)
		fmt.Printf("microseconds: p50 %d p99 %d\n", took[n/2], took[n*99/100])
	default:
		flag.Usage()
		os.Exit(2)
	}
	return nil
}

func main() {
	if err := run(); err != nil && !errors.Is(err, flag.ErrHelp) {
		fmt.Fprintln(os.Stderr, "reclaimctl:", err)
		os.Exit(1)
	}
}
