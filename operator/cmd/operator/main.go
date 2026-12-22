// Command operator runs the Reclaim controller.
package main

import (
	"flag"
	"os"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	reclaimv1 "github.com/mahitCherkui/reclaim/operator/api/v1alpha1"
	"github.com/mahitCherkui/reclaim/operator/internal/agent"
	"github.com/mahitCherkui/reclaim/operator/internal/controller"
)

func main() {
	metricsAddr := flag.String("metrics-bind-address", ":8080", "address for Prometheus metrics")
	probeAddr := flag.String("health-probe-bind-address", ":8081", "address for health probes")
	leaderElect := flag.Bool("leader-elect", true, "run only one active operator")
	tlsDir := flag.String("agent-tls-dir", "", "directory with ca.crt, tls.crt and tls.key for agents")
	insecure := flag.Bool("agent-insecure", false, "talk to agents without TLS; for tests only")
	sync := flag.Duration("sync-period", 5*time.Second, "how often each pod is sampled")
	namespace := flag.String("namespace", "", "watch one namespace; empty watches all")
	opts := zap.Options{}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()
	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))
	log := ctrl.Log.WithName("setup")
	fail := func(err error, what string) {
		if err != nil {
			log.Error(err, what)
			os.Exit(1)
		}
	}
	if (*tlsDir == "") != *insecure {
		log.Info("set exactly one of --agent-tls-dir and --agent-insecure")
		os.Exit(1)
	}

	scheme := runtime.NewScheme()
	fail(clientgoscheme.AddToScheme(scheme), "scheme")
	fail(reclaimv1.AddToScheme(scheme), "scheme")
	cfg := ctrl.GetConfigOrDie()
	// Growths must not wait behind status updates in the client's own rate limiter.
	cfg.QPS, cfg.Burst = 200, 400
	cacheOpts := cache.Options{ByObject: map[client.Object]cache.ByObject{
		// Pod specs can be large. Keep only what the controller reads.
		&corev1.Pod{}: {Transform: controller.TrimPod},
	}}
	if *namespace != "" {
		cacheOpts.DefaultNamespaces = map[string]cache.Config{*namespace: {}}
	}
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme: scheme, Cache: cacheOpts,
		Metrics:                metricsserver.Options{BindAddress: *metricsAddr},
		HealthProbeBindAddress: *probeAddr,
		LeaderElection:         *leaderElect, LeaderElectionID: "reclaim-operator.reclaim.dev",
		LeaderElectionReleaseOnCancel: true,
	})
	fail(err, "manager")
	ctx := ctrl.SetupSignalHandler()
	fail((&controller.Reconciler{
		Client: mgr.GetClient(), Recorder: mgr.GetEventRecorder("reclaim-operator"),
		Dial: agent.NewDialer(*tlsDir), Now: time.Now, SyncPeriod: *sync, Lifetime: ctx,
	}).SetupWithManager(mgr), "controller")
	fail(mgr.AddHealthzCheck("ping", healthz.Ping), "healthz")
	fail(mgr.AddReadyzCheck("ping", healthz.Ping), "readyz")
	fail(mgr.Start(ctx), "run")
}
