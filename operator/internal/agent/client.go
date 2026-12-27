// Package agent talks to the reclaim-agentd sidecar.
package agent

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"math"
	"net"
	"os"
	"path/filepath"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/backoff"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/mahitCherkui/reclaim/operator/internal/agentpb"
	"github.com/mahitCherkui/reclaim/operator/internal/policy"
)

// ServerName is the DNS name every agent certificate carries. Pods have no stable name, so
// an agent is trusted for holding this certificate and not for its address.
const ServerName = "reclaim-agent"

const (
	callTimeout  = 5 * time.Second
	purgeTimeout = 10 * time.Second // jemalloc frees gigabytes a second
)

var reconnect = backoff.Config{BaseDelay: 500 * time.Millisecond, Multiplier: 1.6, Jitter: 0.2, MaxDelay: 5 * time.Second}

// maxEvents is how many events a second an agent may send. Honest ones send about 20 at most.
const maxEvents = 100

var errFlood = errors.New("the agent sends too many events")

// Stats is one full reading.
type Stats struct {
	policy.Usage
	Limit     int64 // math.MaxInt64 when unlimited
	Resident  int64
	Swap      int64
	OOMKills  int64
	Processes int
}

// PurgeResult describes a finished purge.
type PurgeResult struct {
	Before, After int64
	Duration      time.Duration
	// Cost is the CPU time of the purge and of faulting in again what it freed. Zero if the
	// agent is too old to say.
	Cost time.Duration
	// ServiceCPU is what the service used in the Elapsed time before the purge.
	ServiceCPU, Elapsed time.Duration
}

// Freed is the drop in container usage.
func (p PurgeResult) Freed() int64 { return max(0, p.Before-p.After) }

// Client is a connection to one agent.
type Client interface {
	Stats(ctx context.Context) (Stats, error)
	Purge(ctx context.Context, requestID string) (PurgeResult, error)
	// Watch calls onEvent for each event until the stream ends, and returns why it ended.
	Watch(ctx context.Context, w Watch, onEvent func(Event)) error
	Close() error
}

// Watch says when an agent reports usage at once.
type Watch struct {
	Watermark int64         // 0 for heartbeats only
	Interval  time.Duration // how often usage is compared with it; 0 for the agent's default of 50 ms
	// WorkingSet leaves out page cache that the kernel can drop.
	WorkingSet bool
}

// Event is one reading from a watch.
type Event struct {
	Current, Limit, OOMKills int64
	InactiveFile, Swap       int64
	Above                    bool
	// Heap is set on heartbeats, unless a purge is running.
	Heap *policy.Usage
}

// Dialer opens connections to agents.
type Dialer func(addr string) (Client, error)

// NewDialer reads ca.crt, tls.crt and tls.key from dir. Files are read for each handshake, so
// rotated certificates are picked up. An empty dir disables TLS and is meant for tests.
func NewDialer(dir string) Dialer {
	return func(addr string) (Client, error) {
		creds := insecure.NewCredentials()
		if dir != "" {
			var err error
			if creds, err = loadTLS(dir); err != nil {
				return nil, err
			}
			creds = reloading{creds, dir}
		}
		conn, err := grpc.NewClient("passthrough:///"+addr, grpc.WithTransportCredentials(creds),
			// The default waits up to two minutes, and until then a pod cannot say that it needs memory.
			grpc.WithConnectParams(grpc.ConnectParams{Backoff: reconnect, MinConnectTimeout: callTimeout}))
		if err != nil {
			return nil, err
		}
		return &client{conn: conn, rpc: agentpb.NewReclaimAgentClient(conn)}, nil
	}
}

// reloading reads the certificates again for every handshake. A connection outlives them: it is made
// again whenever the agent restarts.
type reloading struct {
	credentials.TransportCredentials
	dir string
}

func (r reloading) ClientHandshake(ctx context.Context, authority string, conn net.Conn) (net.Conn, credentials.AuthInfo, error) {
	creds, err := loadTLS(r.dir)
	if err != nil {
		return nil, nil, err
	}
	return creds.ClientHandshake(ctx, authority, conn)
}

func (r reloading) Clone() credentials.TransportCredentials {
	return reloading{r.TransportCredentials.Clone(), r.dir}
}

func loadTLS(dir string) (credentials.TransportCredentials, error) {
	cert, err := tls.LoadX509KeyPair(filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key"))
	if err != nil {
		return nil, err
	}
	ca, err := os.ReadFile(filepath.Join(dir, "ca.crt"))
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(ca) {
		return nil, errors.New("ca.crt holds no certificate")
	}
	return credentials.NewTLS(&tls.Config{
		Certificates: []tls.Certificate{cert}, RootCAs: pool, ServerName: ServerName, MinVersion: tls.VersionTLS13,
	}), nil
}

type client struct {
	conn *grpc.ClientConn
	rpc  agentpb.ReclaimAgentClient
}

func micros(v uint64) time.Duration {
	return time.Duration(min(v, math.MaxInt64/1000)) * time.Microsecond
}

func signed(v uint64) int64 { return int64(min(v, math.MaxInt64)) }

func (c *client) Stats(ctx context.Context) (Stats, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	r, err := c.rpc.GetStats(ctx, &agentpb.GetStatsRequest{})
	if err != nil {
		return Stats{}, err
	}
	if r.GetCurrentBytes() == 0 {
		return Stats{}, errors.New("agent reports zero usage: cgroup files are not readable")
	}
	return Stats{
		Usage: policy.Usage{
			Current:      signed(r.GetCurrentBytes()),
			InactiveFile: signed(r.GetInactiveFileBytes()),
			Reclaimable:  signed(r.GetDirtyBytes() + r.GetMuzzyBytes()),
			Allocated:    signed(r.GetAllocatedBytes()),
			Active:       signed(r.GetActiveBytes()),
			ActiveFile:   signed(r.GetActiveFileBytes()),
			Shared:       signed(r.GetShmemBytes()),
			Kernel:       signed(r.GetKernelBytes()),
		},
		Swap:      signed(r.GetSwapBytes()),
		Limit:     signed(r.GetMaxBytes()),
		Resident:  signed(r.GetResidentBytes()),
		OOMKills:  signed(r.GetOomKills()),
		Processes: int(r.GetProcesses()),
	}, nil
}

func (c *client) Purge(ctx context.Context, requestID string) (PurgeResult, error) {
	ctx, cancel := context.WithTimeout(ctx, purgeTimeout)
	defer cancel()
	r, err := c.rpc.Purge(ctx, &agentpb.PurgeRequest{RequestId: requestID})
	if err != nil {
		return PurgeResult{}, fmt.Errorf("purge: %w", err)
	}
	return PurgeResult{
		Before: signed(r.GetBeforeBytes()), After: signed(r.GetAfterBytes()),
		Duration: micros(r.GetDurationUs()), Cost: micros(r.GetCostCpuUs()),
		ServiceCPU: micros(r.GetServiceCpuUs()), Elapsed: micros(r.GetServiceElapsedUs()),
	}, nil
}

func (c *client) Watch(ctx context.Context, w Watch, onEvent func(Event)) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stream, err := c.rpc.WatchPressure(ctx, &agentpb.WatchRequest{
		WatermarkBytes: uint64(max(0, w.Watermark)), IntervalMs: uint32(max(0, w.Interval.Milliseconds())), WorkingSet: w.WorkingSet})
	if err != nil {
		return err
	}
	// Heartbeats arrive every second. Silence means the network or the agent is gone, which a
	// broken connection alone may not reveal for minutes.
	silence := time.AfterFunc(callTimeout, cancel)
	defer silence.Stop()
	second, events := time.Now(), 0
	for {
		e, err := stream.Recv()
		if err != nil {
			return err
		}
		silence.Reset(callTimeout)
		if now := time.Now(); now.Sub(second) >= time.Second {
			second, events = now, 0
		}
		if events++; events > maxEvents {
			return errFlood
		}
		ev := Event{Current: signed(e.GetCurrentBytes()), Limit: signed(e.GetMaxBytes()),
			OOMKills: signed(e.GetOomKills()), Above: e.GetAboveWatermark(),
			InactiveFile: signed(e.GetInactiveFileBytes()), Swap: signed(e.GetSwapBytes())}
		if e.GetHasHeap() {
			ev.Heap = &policy.Usage{Current: ev.Current, InactiveFile: ev.InactiveFile,
				Reclaimable: signed(e.GetReclaimableBytes()), Allocated: signed(e.GetAllocatedBytes()), Active: signed(e.GetActiveBytes()),
				ActiveFile: signed(e.GetActiveFileBytes()), Shared: signed(e.GetShmemBytes()), Kernel: signed(e.GetKernelBytes())}
		}
		onEvent(ev)
	}
}

func (c *client) Close() error { return c.conn.Close() }
