// Package agent talks to the reclaim-agentd sidecar.
package agent

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/mahitCherkui/reclaim/operator/internal/agentpb"
	"github.com/mahitCherkui/reclaim/operator/internal/policy"
)

// ServerName is the DNS name every agent certificate carries. Pods have no stable name, so
// an agent is trusted for holding this certificate and not for its address.
const ServerName = "reclaim-agent"

const callTimeout = 5 * time.Second

// Stats is one full reading.
type Stats struct {
	policy.Usage
	Limit     int64 // math.MaxInt64 when unlimited
	Resident  int64
	OOMKills  int64
	Processes int
}

// PurgeResult describes a finished purge.
type PurgeResult struct {
	Before, After int64
	Duration      time.Duration
}

// Freed is the drop in container usage.
func (p PurgeResult) Freed() int64 { return max(0, p.Before-p.After) }

// Client is a connection to one agent.
type Client interface {
	Stats(ctx context.Context) (Stats, error)
	Purge(ctx context.Context, requestID string) (PurgeResult, error)
	// Watch calls onEvent for each event until the stream ends, and returns why it ended.
	Watch(ctx context.Context, watermark int64, onEvent func(Event)) error
	Close() error
}

// Event is one reading from a watch.
type Event struct {
	Current, Limit, OOMKills int64
	Above                    bool
	// Heap is set on heartbeats, unless a purge is running.
	Heap *policy.Usage
}

// Dialer opens connections to agents.
type Dialer func(addr string) (Client, error)

// NewDialer reads ca.crt, tls.crt and tls.key from dir. Files are read for each connection, so
// rotated certificates are picked up. An empty dir disables TLS and is meant for tests.
func NewDialer(dir string) Dialer {
	return func(addr string) (Client, error) {
		creds := insecure.NewCredentials()
		if dir != "" {
			var err error
			if creds, err = loadTLS(dir); err != nil {
				return nil, err
			}
		}
		conn, err := grpc.NewClient("passthrough:///"+addr, grpc.WithTransportCredentials(creds))
		if err != nil {
			return nil, err
		}
		return &client{conn: conn, rpc: agentpb.NewReclaimAgentClient(conn)}, nil
	}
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
		},
		Limit:     signed(r.GetMaxBytes()),
		Resident:  signed(r.GetResidentBytes()),
		OOMKills:  signed(r.GetOomKills()),
		Processes: int(r.GetProcesses()),
	}, nil
}

func (c *client) Purge(ctx context.Context, requestID string) (PurgeResult, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	r, err := c.rpc.Purge(ctx, &agentpb.PurgeRequest{RequestId: requestID})
	if err != nil {
		return PurgeResult{}, fmt.Errorf("purge: %w", err)
	}
	return PurgeResult{
		Before: signed(r.GetBeforeBytes()), After: signed(r.GetAfterBytes()),
		Duration: time.Duration(signed(r.GetDurationUs())) * time.Microsecond,
	}, nil
}

func (c *client) Watch(ctx context.Context, watermark int64, onEvent func(Event)) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stream, err := c.rpc.WatchPressure(ctx, &agentpb.WatchRequest{WatermarkBytes: uint64(max(0, watermark))})
	if err != nil {
		return err
	}
	// Heartbeats arrive every second. Silence means the network or the agent is gone, which a
	// broken connection alone may not reveal for minutes.
	silence := time.AfterFunc(callTimeout, cancel)
	defer silence.Stop()
	for {
		e, err := stream.Recv()
		if err != nil {
			return err
		}
		silence.Reset(callTimeout)
		ev := Event{Current: signed(e.GetCurrentBytes()), Limit: signed(e.GetMaxBytes()),
			OOMKills: signed(e.GetOomKills()), Above: e.GetAboveWatermark()}
		if e.GetHasHeap() {
			ev.Heap = &policy.Usage{Current: ev.Current, InactiveFile: signed(e.GetInactiveFileBytes()),
				Reclaimable: signed(e.GetReclaimableBytes()), Allocated: signed(e.GetAllocatedBytes())}
		}
		onEvent(ev)
	}
}

func (c *client) Close() error { return c.conn.Close() }
