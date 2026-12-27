package agent

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"

	"github.com/mahitCherkui/reclaim/operator/internal/agentpb"
)

type fakeServer struct {
	agentpb.UnimplementedReclaimAgentServer
	stats *agentpb.MemoryStats
}

func (f fakeServer) GetStats(context.Context, *agentpb.GetStatsRequest) (*agentpb.MemoryStats, error) {
	return f.stats, nil
}

func (fakeServer) Purge(_ context.Context, r *agentpb.PurgeRequest) (*agentpb.PurgeResult, error) {
	return &agentpb.PurgeResult{BeforeBytes: 100, AfterBytes: uint64(len(r.GetRequestId())), DurationUs: 1500,
		CostCpuUs: 2500, ServiceCpuUs: 3000, ServiceElapsedUs: 9000}, nil
}

func (fakeServer) WatchPressure(r *agentpb.WatchRequest, s grpc.ServerStreamingServer[agentpb.PressureEvent]) error {
	_ = s.Send(&agentpb.PressureEvent{CurrentBytes: 7, HasHeap: true, ReclaimableBytes: 3, AllocatedBytes: 2})
	_ = s.Send(&agentpb.PressureEvent{CurrentBytes: r.GetWatermarkBytes(), MaxBytes: math.MaxUint64, AboveWatermark: true})
	return nil
}

type authority struct {
	t    *testing.T
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pem  []byte
}

func (a *authority) sign(tmpl *x509.Certificate) ([]byte, *ecdsa.PrivateKey) {
	a.t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		a.t.Fatal(err)
	}
	tmpl.SerialNumber = big.NewInt(time.Now().UnixNano())
	tmpl.NotBefore, tmpl.NotAfter = time.Now().Add(-time.Hour), time.Now().Add(time.Hour)
	parent, signer := a.cert, a.key
	if parent == nil {
		parent, signer = tmpl, key
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, parent, &key.PublicKey, signer)
	if err != nil {
		a.t.Fatal(err)
	}
	return der, key
}

func newAuthority(t *testing.T) *authority {
	a := &authority{t: t}
	der, key := a.sign(&x509.Certificate{Subject: pkix.Name{CommonName: "ca"}, IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign})
	a.cert, _ = x509.ParseCertificate(der)
	a.key, a.pem = key, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	return a
}

// write puts a certificate for name, and the CA that peers must have, into dir.
func (a *authority) write(dir, name string) {
	a.t.Helper()
	der, key := a.sign(&x509.Certificate{Subject: pkix.Name{CommonName: name}, DNSNames: []string{name},
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth}})
	k, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		a.t.Fatal(err)
	}
	for file, data := range map[string][]byte{"ca.crt": a.pem,
		"tls.crt": pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		"tls.key": pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: k})} {
		if err := os.WriteFile(filepath.Join(dir, file), data, 0o600); err != nil {
			a.t.Fatal(err)
		}
	}
}

// serve runs an agent with a certificate for name that accepts clients signed by a.
func serve(t *testing.T, a *authority, name string, srv agentpb.ReclaimAgentServer) string {
	t.Helper()
	var opts []grpc.ServerOption
	if a != nil {
		dir := t.TempDir()
		a.write(dir, name)
		cert, err := tls.LoadX509KeyPair(filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key"))
		if err != nil {
			t.Fatal(err)
		}
		pool := x509.NewCertPool()
		pool.AddCert(a.cert)
		opts = append(opts, grpc.Creds(credentials.NewTLS(&tls.Config{Certificates: []tls.Certificate{cert},
			ClientCAs: pool, ClientAuth: tls.RequireAndVerifyClientCert})))
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := grpc.NewServer(opts...)
	agentpb.RegisterReclaimAgentServer(s, srv)
	go func() { _ = s.Serve(l) }()
	t.Cleanup(s.Stop)
	return l.Addr().String()
}

var good = fakeServer{stats: &agentpb.MemoryStats{CurrentBytes: 100, InactiveFileBytes: 10, DirtyBytes: 20, MuzzyBytes: 5, MaxBytes: math.MaxUint64}}

func dial(t *testing.T, dir, addr string) Client {
	t.Helper()
	c, err := NewDialer(dir)(addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func TestCalls(t *testing.T) {
	c := dial(t, "", serve(t, nil, "", good))
	s, err := c.Stats(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if s.Needed() != 65 || s.Limit != math.MaxInt64 {
		t.Errorf("stats = %+v", s)
	}
	p, err := c.Purge(t.Context(), "abc")
	if err != nil || p.Freed() != 97 || p.Duration != 1500*time.Microsecond ||
		p.Cost != 2500*time.Microsecond || p.ServiceCPU != 3*time.Millisecond || p.Elapsed != 9*time.Millisecond {
		t.Errorf("purge = %+v, %v", p, err)
	}
	var got []Event
	if err := c.Watch(t.Context(), Watch{Watermark: 42}, func(e Event) { got = append(got, e) }); err == nil {
		t.Error("a watch that ends must say why")
	}
	if len(got) != 2 || got[0].Heap == nil || got[0].Heap.Reclaimable != 3 || got[0].Heap.Allocated != 2 || got[1].Current != 42 || !got[1].Above || got[1].Heap != nil {
		t.Errorf("events = %+v", got)
	}
}

func TestZeroUsageIsAnError(t *testing.T) {
	c := dial(t, "", serve(t, nil, "", fakeServer{stats: &agentpb.MemoryStats{}}))
	if _, err := c.Stats(t.Context()); err == nil {
		t.Error("an unreadable cgroup must not look like an idle container")
	}
}

func TestMutualTLS(t *testing.T) {
	ca, other := newAuthority(t), newAuthority(t)
	dir := t.TempDir()
	ca.write(dir, "reclaim-operator")
	for name, c := range map[string]struct {
		server *authority
		name   string
		want   string
	}{
		"right agent": {ca, ServerName, ""},
		"other CA":    {other, ServerName, "unknown authority"},
		"other name":  {ca, "somebody-else", "not " + ServerName},
	} {
		_, err := dial(t, dir, serve(t, c.server, c.name, good)).Stats(t.Context())
		if (err == nil) != (c.want == "") || (err != nil && !strings.Contains(err.Error(), c.want)) {
			t.Errorf("%s: err = %v, want %q", name, err, c.want)
		}
	}
}

func TestRotatedCertificatesAreUsedForNewConnections(t *testing.T) {
	old, renewed := newAuthority(t), newAuthority(t)
	dir := t.TempDir()
	dialer := NewDialer(dir)
	old.write(dir, "reclaim-operator")
	addr := serve(t, renewed, ServerName, good)
	try := func() error {
		c, err := dialer(addr)
		if err != nil {
			return err
		}
		defer c.Close()
		_, err = c.Stats(t.Context())
		return err
	}
	if try() == nil {
		t.Fatal("the old CA should be refused")
	}
	renewed.write(dir, "reclaim-operator")
	if err := try(); err != nil {
		t.Errorf("after rotation: %v", err)
	}
}

type floodingServer struct{ fakeServer }

func (floodingServer) WatchPressure(_ *agentpb.WatchRequest, s grpc.ServerStreamingServer[agentpb.PressureEvent]) error {
	for s.Send(&agentpb.PressureEvent{CurrentBytes: 1}) == nil {
	}
	return nil
}

func TestAFloodOfEventsEndsTheWatch(t *testing.T) {
	c := dial(t, "", serve(t, nil, "", floodingServer{}))
	n := 0
	err := c.Watch(t.Context(), Watch{}, func(Event) { n++ })
	if !errors.Is(err, errFlood) || n > maxEvents {
		t.Errorf("got %v after %d events", err, n)
	}
}

func TestMissingFiles(t *testing.T) {
	if _, err := NewDialer(t.TempDir())("127.0.0.1:1"); err == nil {
		t.Error("want an error")
	}
}
