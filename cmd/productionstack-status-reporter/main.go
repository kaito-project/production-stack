/*
Copyright 2026 The KAITO Authors.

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
	"os"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/kaito-project/production-stack/pkg/productionstack-status-reporter/config"
	"github.com/kaito-project/production-stack/pkg/productionstack-status-reporter/controllers"
	"github.com/kaito-project/production-stack/pkg/productionstack-status-reporter/evaluator/util"
	"github.com/kaito-project/production-stack/pkg/productionstack-status-reporter/modelsapi"
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
}

func main() {
	var (
		metricsAddr          string
		probeAddr            string
		enableLeaderElection bool
		leaderElectionID     string
		resyncSeconds        int
		startupGraceSeconds  int
		eventRefreshSeconds  int

		releaseNamespace      string
		istioNamespace        string
		kaitoNamespace        string
		kedaNamespace         string
		gatewayAuthNamespace  string
		bbrNamespace          string
		kedaScalerNamespace   string
		istiodDeployment      string
		kaitoDeployment       string
		bbrDeployment         string
		kedaScalerDeployment  string
		gatewayAuthDeployment string
		gatewayAuthOperator   string
		azureAuthzName        string
		azureAuthzNS          string
		localCSINamespace     string
		localCSIManager       string
		localCSINode          string
		weightWindowSeconds   int
		weightMinMBps         float64
		metricName            string
		metricPort            int
		modelStreaming        bool
		modelsAPIAddr         string
		probePort             int
		probeTimeoutSeconds   int
		modelsAPIDeadline     int
		maxInflightProbes     int
	)

	flag.StringVar(&metricsAddr, "metrics-bind-address", ":8080", "The address the metric endpoint binds to.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	flag.BoolVar(&enableLeaderElection, "leader-elect", true,
		"Enable leader election so only one replica emits events (HA).")
	flag.StringVar(&leaderElectionID, "leader-election-id", "productionstack-status-reporter",
		"The name of the leader election lease.")
	cfg := config.DefaultConfig()
	flag.IntVar(&resyncSeconds, "resync-seconds", int(cfg.ResyncInterval/time.Second), "How often every reason is re-evaluated.")
	flag.IntVar(&startupGraceSeconds, "startup-grace-seconds", int(cfg.StartupGracePeriod/time.Second),
		"Window during which transient startup states are not surfaced as Warning events (0 disables it); a pod still waiting for a node is withheld for at least 5 minutes.")
	flag.IntVar(&eventRefreshSeconds, "event-refresh-seconds", int(cfg.EventRefreshInterval/time.Second),
		"Minimum interval between two writes of the same active Event; must be below 1800.")

	flag.StringVar(&releaseNamespace, "release-namespace", cfg.ReleaseNamespace, "Umbrella chart release namespace (cluster-layer event involvedObject).")
	flag.StringVar(&istioNamespace, "istio-namespace", cfg.IstioNamespace, "Istio control-plane install namespace.")
	flag.StringVar(&kaitoNamespace, "kaito-namespace", cfg.KaitoNamespace, "KAITO controller install namespace.")
	flag.StringVar(&kedaNamespace, "keda-namespace", cfg.KedaNamespace, "KEDA install namespace.")
	flag.StringVar(&gatewayAuthNamespace, "gateway-auth-namespace", cfg.GatewayAuthNamespace, "llm-gateway-auth install namespace.")
	flag.StringVar(&bbrNamespace, "bbr-namespace", cfg.BBRNamespace, "body-based-routing install namespace.")
	flag.StringVar(&kedaScalerNamespace, "keda-scaler-namespace", cfg.KedaScalerNamespace, "keda-kaito-scaler install namespace.")
	flag.StringVar(&istiodDeployment, "istiod-deployment", cfg.IstiodDeployment, "Istio control-plane (istiod) Deployment name.")
	flag.StringVar(&kaitoDeployment, "kaito-deployment", cfg.KaitoDeployment, "KAITO workspace controller Deployment name.")
	flag.StringVar(&bbrDeployment, "bbr-deployment", cfg.BBRDeployment, "body-based-routing Deployment name.")
	flag.StringVar(&kedaScalerDeployment, "keda-scaler-deployment", cfg.KedaScalerDeployment, "keda-kaito-scaler Deployment name.")
	flag.StringVar(&gatewayAuthDeployment, "gateway-auth-deployment", cfg.GatewayAuthDeployment, "apikey-authz ext_authz Deployment name (apikey/hybrid auth); empty disables the check.")
	flag.StringVar(&gatewayAuthOperator, "gateway-auth-operator-deployment", cfg.GatewayAuthOperatorDeployment, "apikey-operator Deployment name (apikey/hybrid auth); empty disables the check.")
	flag.StringVar(&azureAuthzName, "azure-authz-deployment", "", "Optional azure-authz ext_authz Deployment name (azure/hybrid auth); empty disables the check.")
	flag.StringVar(&azureAuthzNS, "azure-authz-namespace", "", "azure-authz ext_authz Deployment namespace.")
	flag.StringVar(&localCSINamespace, "local-csi-namespace", cfg.LocalCSIDriver.Namespace, "Local CSI driver install namespace; empty disables the local CSI driver checks.")
	flag.StringVar(&localCSIManager, "local-csi-manager-deployment", cfg.LocalCSIDriver.ManagerDeployment, "Local CSI driver manager Deployment name; empty skips the manager check.")
	flag.StringVar(&localCSINode, "local-csi-node-daemonset", cfg.LocalCSIDriver.NodeDaemonSet, "Local CSI driver node DaemonSet name; empty skips the node check.")
	flag.IntVar(&weightWindowSeconds, "weight-download-window-seconds", int(cfg.WeightDownload.WindowDuration/time.Second), "Sliding-window length for inferencesetModelDownloadSlow.")
	flag.Float64Var(&weightMinMBps, "weight-download-min-mbps", cfg.WeightDownload.MinMBps, "Throughput threshold (MB/s) for inferencesetModelDownloadSlow.")
	flag.StringVar(&metricName, "weight-download-metric", cfg.MetricName, "Prometheus gauge name for the vLLM model-pod download throughput.")
	flag.IntVar(&metricPort, "weight-download-metric-port", cfg.MetricPort, "Port exposing the throughput metric on the vLLM model pod.")
	flag.BoolVar(&modelStreaming, "model-streaming-enabled", cfg.ModelStreamingEnabled, "Must match KAITO's ModelStreaming feature gate; selects the ModelMirror downloader for InferenceSets that do not opt out of streaming.")
	flag.StringVar(&modelsAPIAddr, "models-api-bind-address", cfg.ModelsAPIBindAddress,
		"The address the OpenAI-compatible model discovery endpoint binds to (empty disables it).")
	flag.IntVar(&probePort, "models-api-probe-port", cfg.ModelsAPIProbePort,
		"Inference-server port the models API probes for GET /v1/models on each leader pod.")
	flag.IntVar(&probeTimeoutSeconds, "models-api-probe-timeout-seconds", int(cfg.ModelsAPIProbeTimeout/time.Second),
		"Timeout of one models-API probe of a leader pod; --models-api-deadline-seconds also caps it.")
	flag.IntVar(&modelsAPIDeadline, "models-api-deadline-seconds", int(cfg.ModelsAPIDeadline/time.Second),
		"Deadline of one models-API request; keep it below the Gateway route timeout.")
	flag.IntVar(&maxInflightProbes, "models-api-max-inflight-probes", cfg.ModelsAPIMaxInflightProbes,
		"Maximum concurrent models-API probes per replica.")

	opts := zap.Options{Development: true}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))

	cfg.ReleaseNamespace = releaseNamespace
	cfg.IstioNamespace = istioNamespace
	cfg.KaitoNamespace = kaitoNamespace
	cfg.KedaNamespace = kedaNamespace
	cfg.GatewayAuthNamespace = gatewayAuthNamespace
	cfg.BBRNamespace = bbrNamespace
	cfg.KedaScalerNamespace = kedaScalerNamespace
	cfg.IstiodDeployment = istiodDeployment
	cfg.KaitoDeployment = kaitoDeployment
	cfg.BBRDeployment = bbrDeployment
	cfg.KedaScalerDeployment = kedaScalerDeployment
	cfg.GatewayAuthDeployment = gatewayAuthDeployment
	cfg.GatewayAuthOperatorDeployment = gatewayAuthOperator
	cfg.AzureAuthz = config.AzureAuthzRef{Name: azureAuthzName, Namespace: azureAuthzNS}
	cfg.LocalCSIDriver = config.LocalCSIDriverRef{Namespace: localCSINamespace, ManagerDeployment: localCSIManager, NodeDaemonSet: localCSINode}
	cfg.WeightDownload.WindowDuration = time.Duration(weightWindowSeconds) * time.Second
	cfg.WeightDownload.MinMBps = weightMinMBps
	cfg.MetricName = metricName
	cfg.MetricPort = metricPort
	cfg.ModelStreamingEnabled = modelStreaming
	cfg.ResyncInterval = time.Duration(resyncSeconds) * time.Second
	cfg.StartupGracePeriod = time.Duration(startupGraceSeconds) * time.Second
	cfg.EventRefreshInterval = time.Duration(eventRefreshSeconds) * time.Second
	cfg.ModelsAPIBindAddress = modelsAPIAddr
	cfg.ModelsAPIProbePort = probePort
	cfg.ModelsAPIProbeTimeout = time.Duration(probeTimeoutSeconds) * time.Second
	cfg.ModelsAPIDeadline = time.Duration(modelsAPIDeadline) * time.Second
	cfg.ModelsAPIMaxInflightProbes = maxInflightProbes
	if err := cfg.Validate(); err != nil {
		setupLog.Error(err, "invalid configuration")
		os.Exit(1)
	}

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsserver.Options{BindAddress: metricsAddr},
		HealthProbeBindAddress: probeAddr,
		LeaderElection:         enableLeaderElection,
		LeaderElectionID:       leaderElectionID,
		Cache: cache.Options{
			// Only the models API reads these from the cache, and only managed
			// namespaces and leader pods; other Pod reads use the clientset.
			ByObject: map[client.Object]cache.ByObject{
				&corev1.Namespace{}: {
					Label: labels.SelectorFromSet(labels.Set{util.ManagedByLabel: util.ManagedByValue}),
				},
				&corev1.Pod{}: {Label: modelsapi.LeaderPodSelector()},
			},
		},
	})
	if err != nil {
		setupLog.Error(err, "unable to start manager")
		os.Exit(1)
	}

	if err := controllers.SetupWithManager(mgr, cfg); err != nil {
		setupLog.Error(err, "unable to set up status reporter")
		os.Exit(1)
	}

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up ready check")
		os.Exit(1)
	}

	setupLog.Info("starting manager")
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		setupLog.Error(err, "problem running manager")
		os.Exit(1)
	}
}
