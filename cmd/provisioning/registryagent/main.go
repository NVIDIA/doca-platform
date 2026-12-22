/*
Copyright 2026 NVIDIA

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
	"flag"
	"fmt"
	"os"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	"github.com/nvidia/doca-platform/internal/provisioning/bfbregistry/registryagent"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/klog/v2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
)

const (
	podNameEnvironment      = "POD_NAME"
	podNamespaceEnvironment = "POD_NAMESPACE"
)

type options struct {
	bfbDir                 string
	healthProbeBindAddress string
}

func main() {
	opts := options{}
	flag.StringVar(&opts.bfbDir, "bfb-dir", "/bfb", "directory that stores BFB files")
	flag.StringVar(&opts.healthProbeBindAddress, "health-probe-bind-address", ":8445", "address for the readiness endpoint")
	klog.InitFlags(nil)
	flag.Parse()
	ctrl.SetLogger(klog.Background())

	if err := run(opts); err != nil {
		ctrl.Log.WithName("setup").Error(err, "registry-agent failed")
		os.Exit(1)
	}
}

func run(opts options) error {
	podName := os.Getenv(podNameEnvironment)
	podNamespace := os.Getenv(podNamespaceEnvironment)
	if podName == "" || podNamespace == "" {
		return fmt.Errorf("%s and %s must be set", podNameEnvironment, podNamespaceEnvironment)
	}

	scheme := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(provisioningv1.AddToScheme(scheme))

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: opts.healthProbeBindAddress,
		LeaderElection:         false,
		Client: client.Options{
			Cache: &client.CacheOptions{
				// The agent has get and patch on Pods, but not list or watch. Its
				// own Pod is therefore always read directly from the API server.
				DisableFor: []client.Object{&corev1.Pod{}},
			},
		},
	})
	if err != nil {
		return fmt.Errorf("create manager: %w", err)
	}

	podAnnotations := registryagent.NewPodAnnotationStore(
		mgr.GetClient(),
		client.ObjectKey{Namespace: podNamespace, Name: podName},
	)
	files := registryagent.NewFileStore(opts.bfbDir)
	startup := &registryagent.StartupState{}
	reconciler := registryagent.NewBFBReconciler(
		mgr.GetClient(),
		files,
		podAnnotations,
		startup,
		registryagent.HTTPDownloader{},
	)
	if err := reconciler.SetupWithManager(mgr); err != nil {
		return fmt.Errorf("set up BFB reconciler: %w", err)
	}
	blueFieldSoftwareReconciler := registryagent.NewBlueFieldSoftwareReconciler(
		mgr.GetClient(),
		files,
		podAnnotations,
		startup,
		registryagent.HTTPDownloader{},
		registryagent.CommandPLDMUnpacker{},
	)
	if err := blueFieldSoftwareReconciler.SetupWithManager(mgr); err != nil {
		return fmt.Errorf("set up BlueFieldSoftware reconciler: %w", err)
	}
	if err := mgr.Add(registryagent.NewStartupScanner(
		mgr.GetCache(),
		mgr.GetClient(),
		podAnnotations,
		files,
		startup,
	)); err != nil {
		return fmt.Errorf("add startup scanner: %w", err)
	}
	readiness := registryagent.NewReadiness(mgr.GetClient(), files, podAnnotations, startup)
	if err := mgr.AddReadyzCheck("registry-files", readiness.Check); err != nil {
		return fmt.Errorf("add readiness check: %w", err)
	}

	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		return fmt.Errorf("run manager: %w", err)
	}
	return nil
}
