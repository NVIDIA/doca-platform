/*
Copyright 2024 NVIDIA

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"time"

	dpuservicev1 "github.com/nvidia/doca-platform/api/dpuservice/v1alpha1"
	"github.com/nvidia/doca-platform/internal/features"
	ipamcontroller "github.com/nvidia/doca-platform/internal/pod-ipam-injector/controllers"
	sfcsetcontroller "github.com/nvidia/doca-platform/internal/servicechainset/controllers"
	"github.com/nvidia/doca-platform/internal/utils"
	"github.com/nvidia/doca-platform/internal/utils/tracing"
	"github.com/nvidia/doca-platform/pkg/health"
	nvipamv1 "github.com/nvidia/doca-platform/third_party/api/nvipam/api/v1alpha1"

	"github.com/spf13/pflag"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/component-base/logs"
	logsv1 "k8s.io/component-base/logs/api/v1"
	_ "k8s.io/component-base/logs/json/register"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/metrics/filters"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
)

// hostServiceAccountDir holds a token/CA bundle for the cluster this pod is actually
// scheduled on. When this controller is deployed "in-cluster" to manage a remote DPU
// tenant cluster, ctrl.GetConfigOrDie() resolves to that tenant cluster instead (its
// KUBERNETES_SERVICE_HOST/PORT and default serviceaccount path are overridden for
// that purpose) - so the metrics endpoint's TokenReview/SubjectAccessReview auth needs
// its own config pointed at the host apiserver Prometheus actually authenticates against.
const hostServiceAccountDir = "/var/run/secrets/host-cluster/serviceaccount"

func hostClusterConfig() (*rest.Config, error) {
	tokenFile := filepath.Join(hostServiceAccountDir, "token")
	if _, err := os.Stat(tokenFile); err != nil {
		return nil, fmt.Errorf("host cluster service account token unavailable: %w", err)
	}
	return &rest.Config{
		Host:            "https://kubernetes.default.svc",
		BearerTokenFile: tokenFile,
		TLSClientConfig: rest.TLSClientConfig{
			CAFile: filepath.Join(hostServiceAccountDir, "ca.crt"),
		},
	}, nil
}

var (
	scheme     = runtime.NewScheme()
	setupLog   = ctrl.Log.WithName("setup")
	logOptions = logs.NewOptions()
	fs         = pflag.CommandLine
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(dpuservicev1.AddToScheme(scheme))
	utilruntime.Must(nvipamv1.AddToScheme(scheme))
	// +kubebuilder:scaffold:scheme
}

// Add RBAC for the metrics endpoint.
// +kubebuilder:rbac:groups=authentication.k8s.io,resources=tokenreviews,verbs=create
// +kubebuilder:rbac:groups=authorization.k8s.io,resources=subjectaccessreviews,verbs=create

func main() {
	var metricsAddr string
	var pprofBindAddr string
	var enableLeaderElection bool
	var probeAddr string
	var insecureMetrics bool
	var enableHTTP2 bool
	var syncPeriod time.Duration
	var leaderElectionNamespace string
	var kubeAPIQPS float32
	var kubeAPIBurst int
	var serviceInterfaceSetWorkers int
	var nsiWorkers int
	var tracingOpts tracing.FlagOptions
	fs.StringVar(&metricsAddr, "metrics-bind-address", ":8080", "The address the metric endpoint binds to.")
	fs.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	fs.StringVar(&pprofBindAddr, "pprof-bind-address", "", "The address the pprof endpoint binds to.")
	// --leader-elect defaults to false so `make run` / tests skip the Lease entirely
	// (otherwise startup blocks for ~LeaseDuration waiting for stale leases).
	// Production deployment manifests pass --leader-elect to opt into HA.
	fs.BoolVar(&enableLeaderElection, "leader-elect", false,
		"Enable leader election for controller manager. "+
			"Enabling this will ensure there is only one active controller manager.")
	fs.StringVar(&leaderElectionNamespace, "leader-election-namespace", "", "The namespace used for creating the leader election lock")

	fs.BoolVar(&insecureMetrics, "insecure-metrics", false,
		"If set the metrics endpoint is served insecure without AuthN/AuthZ.")
	fs.BoolVar(&enableHTTP2, "enable-http2", false,
		"If set, HTTP/2 will be enabled for the metrics and webhook servers")
	fs.DurationVar(&syncPeriod, "sync-period", 10*time.Minute,
		"The minimum interval at which watched resources are reconciled.")
	fs.Float32Var(&kubeAPIQPS, "kube-api-qps", 50, "The QPS limit of the client to the API server.")
	fs.IntVar(&kubeAPIBurst, "kube-api-burst", 100, "The burst limit of the client to the API server.")
	fs.IntVar(&serviceInterfaceSetWorkers, "service-interface-set-workers", 10, "The number of ServiceInterfaceSets reconciled at once.")
	fs.IntVar(&nsiWorkers, "nsi-workers", 10, "The number of nodes the NodeServiceInterfaces controller syncs at once.")
	tracing.AddFlags(&tracingOpts, fs)
	logsv1.AddFlags(logOptions, fs)
	features.MutableGates.AddFlag(fs)

	pflag.Parse()
	if err := logsv1.ValidateAndApply(logOptions, nil); err != nil {
		setupLog.Error(err, "unable to start manager")
		os.Exit(1)
	}
	ctrl.SetLogger(klog.Background())

	shutdownTracing, err := tracing.SetupTracerProviderFromFlags(context.Background(), sfcsetcontroller.TracingServiceName, tracingOpts)
	if err != nil {
		setupLog.Error(err, "unable to set up tracing")
		os.Exit(1)
	}
	defer shutdownTracing()

	// if the enable-http2 flag is false (the default), http/2 should be disabled
	// due to its vulnerabilities. More specifically, disabling http/2 will
	// prevent from being vulnerable to the HTTP/2 Stream Cancelation and
	// Rapid Reset CVEs. For more information see:
	// - https://github.com/advisories/GHSA-qppj-fm5r-hxr3
	// - https://github.com/advisories/GHSA-4374-p667-p6c8
	disableHTTP2 := func(c *tls.Config) {
		setupLog.Info("disabling http/2")
		c.NextProtos = []string{"http/1.1"}
	}

	tlsOpts := []func(*tls.Config){}
	if !enableHTTP2 {
		tlsOpts = append(tlsOpts, disableHTTP2)
	}

	webhookServer := webhook.NewServer(webhook.Options{
		TLSOpts: tlsOpts,
	})

	metricsOpts := metricsserver.Options{
		BindAddress:   metricsAddr,
		SecureServing: true,
	}
	if insecureMetrics {
		metricsOpts.SecureServing = false
	} else {
		hostConfig, err := hostClusterConfig()
		switch {
		case errors.Is(err, os.ErrNotExist):
			setupLog.Info("host cluster token not mounted, using default config for metrics auth")
			hostConfig = ctrl.GetConfigOrDie()
		case err != nil:
			setupLog.Error(err, "unable to build host cluster config for metrics auth")
			os.Exit(1)
		}
		// The provided httpClient is built from the manager (tenant) config and would
		// override the host CA/token, so build one from the host config instead.
		metricsOpts.FilterProvider = func(_ *rest.Config, _ *http.Client) (metricsserver.Filter, error) {
			hostClient, err := rest.HTTPClientFor(hostConfig)
			if err != nil {
				return nil, err
			}
			return filters.WithAuthenticationAndAuthorization(hostConfig, hostClient)
		}
	}

	restConfig := ctrl.GetConfigOrDie()
	restConfig.QPS = kubeAPIQPS
	restConfig.Burst = kubeAPIBurst
	mgr, err := ctrl.NewManager(restConfig, ctrl.Options{
		Scheme:                  scheme,
		Metrics:                 metricsOpts,
		PprofBindAddress:        pprofBindAddr,
		WebhookServer:           webhookServer,
		HealthProbeBindAddress:  probeAddr,
		Cache:                   managerCacheOptions(syncPeriod),
		LeaderElection:          enableLeaderElection,
		LeaderElectionID:        "servicechainset.dpu.nvidia.com",
		LeaderElectionNamespace: leaderElectionNamespace,
		// Release the lease on shutdown so a standby replica can take over within
		// seconds. Safe because main() exits immediately after mgr.Start returns.
		LeaderElectionReleaseOnCancel: true,
		// Handle events from real changes before resync and initial-list events.
		Controller: config.Controller{
			UsePriorityQueue: ptr.To(true),
		},
	})
	if err != nil {
		setupLog.Error(err, "unable to start manager")
		os.Exit(1)
	}
	ctx := ctrl.SetupSignalHandler()
	if err := setupControllers(ctx, mgr, serviceInterfaceSetWorkers, nsiWorkers); err != nil {
		setupLog.Error(err, "unable to create controller")
		os.Exit(1)
	}

	if err := mgr.AddHealthzCheck("healthz", health.APIConnectionCheck(ctx, mgr)); err != nil {
		setupLog.Error(err, "unable to set up health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", health.APIConnectionCheck(ctx, mgr)); err != nil {
		setupLog.Error(err, "unable to set up ready check")
		os.Exit(1)
	}

	setupLog.Info("starting manager")
	if err := mgr.Start(ctx); err != nil {
		setupLog.Error(err, "problem running manager")
		shutdownTracing() // os.Exit skips the deferred call
		os.Exit(1)
	}
}

// managerCacheOptions returns the cache options of the manager.
func managerCacheOptions(syncPeriod time.Duration) cache.Options {
	return cache.Options{
		SyncPeriod: &syncPeriod,
		ByObject: map[client.Object]cache.ByObject{
			&corev1.Pod{}:                         {Transform: ipamcontroller.TransformPodForCache()},
			&dpuservicev1.NodeServiceInterfaces{}: {Transform: sfcsetcontroller.TransformNSIForCache()},
		},
	}
}

// setupControllers registers all the controllers of this binary with mgr.
func setupControllers(ctx context.Context, mgr ctrl.Manager, serviceInterfaceSetWorkers, nsiWorkers int) error {
	// The NSI indexes are shared by several controllers, so they are registered once here.
	if err := utils.SetupNSINodeIndexer(ctx, mgr); err != nil {
		return err
	}
	if err := sfcsetcontroller.SetupNSIEntryNameIndex(ctx, mgr); err != nil {
		return err
	}
	if err := (&sfcsetcontroller.ServiceInterfaceSetReconciler{
		Client:                  mgr.GetClient(),
		Scheme:                  mgr.GetScheme(),
		MaxConcurrentReconciles: serviceInterfaceSetWorkers,
	}).SetupWithManager(ctx, mgr); err != nil {
		return fmt.Errorf("ServiceInterfaceSet: %w", err)
	}
	if err := (&sfcsetcontroller.NodeServiceInterfacesReconciler{
		Client:                  mgr.GetClient(),
		APIReader:               mgr.GetAPIReader(),
		MaxConcurrentReconciles: nsiWorkers,
	}).SetupWithManager(ctx, mgr); err != nil {
		return fmt.Errorf("NodeServiceInterfaces: %w", err)
	}
	if err := (&sfcsetcontroller.ServiceChainSetReconciler{
		Client: mgr.GetClient(),
		Scheme: mgr.GetScheme(),
	}).SetupWithManager(ctx, mgr); err != nil {
		return fmt.Errorf("ServiceChainSet: %w", err)
	}
	if err := (&ipamcontroller.PodIpamReconciler{
		Client: mgr.GetClient(),
		Scheme: mgr.GetScheme(),
	}).SetupWithManager(mgr); err != nil {
		return fmt.Errorf("PodIpam: %w", err)
	}
	if err := (&ipamcontroller.PodRestartController{
		Client: mgr.GetClient(),
		Scheme: mgr.GetScheme(),
	}).SetupWithManager(mgr); err != nil {
		return fmt.Errorf("PodRestart: %w", err)
	}
	return nil
}
