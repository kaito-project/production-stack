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

// Package config holds the productionstack-status-reporter tunables (wired from
// command-line flags / the Helm chart values) plus the fixed reporter-identity
// constants, shared by the evaluators and the controllers (reporter) package.
package config

import (
	"fmt"
	"time"

	"github.com/kaito-project/production-stack/pkg/util/window"
)

const (
	// ReporterComponent is the Event source.component / reportingController
	// value. Operators select on it:
	//   kubectl get events -n kube-system \
	//     --field-selector source=productionstack-status-reporter
	ReporterComponent = "productionstack-status-reporter"

	// ReportingNamespace is where every control-plane Event is published
	// (§1.1: always kube-system).
	ReportingNamespace = "kube-system"

	// defaultReleaseNamespace is the umbrella chart's default release Namespace.
	defaultReleaseNamespace = "kube-system"

	// DefaultMetricName is the Prometheus gauge (bytes/s) a not-yet-Ready vLLM
	// model pod exposes while it downloads its weights.
	DefaultMetricName = "kaito_model_download_speed_bytes_per_second"

	// maxEventRefreshInterval bounds EventRefreshInterval below half of the
	// default kube-apiserver --event-ttl (1h), so an active Event never ages
	// out between refreshes (§1.1).
	maxEventRefreshInterval = 30 * time.Minute
)

// AzureAuthzRef registers the optional azure-authz ext_authz Deployment the
// cluster evaluator probes for clusterAzureAuthzNotReady. azure-authz is
// installed for both azure and hybrid auth (subchart llm-gateway-azureauth); it
// is a fail-closed ext_authz backend, so an outage blocks authenticated
// requests exactly like apikey-authz. When Name is empty the probe is skipped;
// a configured Deployment that does not exist is not reported either (§1.2).
type AzureAuthzRef struct {
	Name      string
	Namespace string
}

// LocalCSIDriverRef registers the local CSI driver installed by the KAITO
// workspace chart, probed for clusterLocalCSIManagerNotReady (the manager
// Deployment) and clusterLocalCSINodeNotReady (the node DaemonSet). An empty
// Namespace disables both checks; an empty ManagerDeployment or NodeDaemonSet
// skips that one (§1.2).
type LocalCSIDriverRef struct {
	Namespace         string
	ManagerDeployment string
	NodeDaemonSet     string
}

// Config holds the evaluator tunables, wired from command-line flags / the
// Helm chart values.
type Config struct {
	// ReleaseNamespace is the umbrella chart's release Namespace.
	ReleaseNamespace string

	// Component install namespaces probed for the cluster-layer reasons.
	IstioNamespace       string
	KaitoNamespace       string
	KedaNamespace        string
	GatewayAuthNamespace string
	BBRNamespace         string
	KedaScalerNamespace  string

	// Deployment names probed for cluster-layer readiness. GatewayAuthDeployment
	// is the apikey-authz ext_authz backend and GatewayAuthOperatorDeployment the
	// apikey-operator that reconciles APIKey CRs (both present only for
	// apikey/hybrid auth). Only the readiness of a Deployment that exists is
	// checked, so a component that is not installed is never reported; an empty
	// name skips the probe altogether.
	IstiodDeployment              string
	KaitoDeployment               string
	BBRDeployment                 string
	KedaScalerDeployment          string
	GatewayAuthDeployment         string
	GatewayAuthOperatorDeployment string

	// AzureAuthz is the optional azure-authz ext_authz Deployment to probe for
	// clusterAzureAuthzNotReady.
	AzureAuthz AzureAuthzRef

	// LocalCSIDriver is the local CSI driver probed for
	// clusterLocalCSIManagerNotReady and clusterLocalCSINodeNotReady.
	LocalCSIDriver LocalCSIDriverRef

	// WeightDownload configures the inferencesetModelDownloadSlow window.
	WeightDownload window.Config
	// MetricName / MetricPort configure the vLLM model-pod throughput scrape.
	MetricName string
	MetricPort int
	// ModelStreamingEnabled mirrors KAITO's ModelStreaming feature gate, which
	// is not visible on any Kubernetes object. It selects the ModelMirror
	// downloader for InferenceSets that do not opt out of streaming (§1.4).
	ModelStreamingEnabled bool

	// ResyncInterval is how often every reason is re-evaluated.
	ResyncInterval time.Duration

	// EventRefreshInterval is the minimum interval between two writes of the
	// same active Event (§1.1).
	EventRefreshInterval time.Duration

	// ModelsAPIBindAddress is where the OpenAI-compatible model discovery
	// endpoint (`GET /v1/models`, `GET /v1/models/{id}`) listens. Empty
	// disables the endpoint.
	ModelsAPIBindAddress string

	// ModelsAPIProbe* configure the models API's leader-pod probes.
	ModelsAPIProbePort    int
	ModelsAPIProbeTimeout time.Duration
	// ModelsAPIDeadline bounds a whole models-API request; keep it below the
	// Gateway route timeout, or clients get a Gateway timeout, not a list.
	ModelsAPIDeadline          time.Duration
	ModelsAPIMaxInflightProbes int

	// StartupGracePeriod is the window during which transient startup states
	// are not surfaced as Warning events. Findings are withheld while the
	// backing resource (or condition transition) is younger than this window
	// (object-age gating) or, for findings without a timestamp, until the
	// problem has persisted this long (debounce). Findings may override the
	// window, a pod that has no node yet is withheld for at least
	// evaluator.NodeProvisioningGracePeriod, and terminal failures bypass it.
	// Set to 0 to disable.
	StartupGracePeriod time.Duration
}

// DefaultConfig returns a Config populated with the proposal defaults.
func DefaultConfig() Config {
	return Config{
		ReleaseNamespace:              defaultReleaseNamespace,
		IstioNamespace:                "istio-system",
		KaitoNamespace:                "kaito-workspace",
		KedaNamespace:                 "keda",
		GatewayAuthNamespace:          "llm-gateway-auth",
		BBRNamespace:                  "kaito-system",
		KedaScalerNamespace:           "keda",
		IstiodDeployment:              "istiod",
		KaitoDeployment:               "kaito-workspace",
		BBRDeployment:                 "body-based-router",
		KedaScalerDeployment:          "keda-kaito-scaler",
		GatewayAuthDeployment:         "apikey-authz",
		GatewayAuthOperatorDeployment: "apikey-operator",
		LocalCSIDriver: LocalCSIDriverRef{
			Namespace:         "kube-system",
			ManagerDeployment: "csi-local-manager",
			NodeDaemonSet:     "csi-local-node",
		},
		WeightDownload: window.Config{
			WindowDuration: 60 * time.Second,
			MinMBps:        20,
		},
		MetricName:            DefaultMetricName,
		MetricPort:            5000,
		ModelStreamingEnabled: true,
		ResyncInterval:        1 * time.Minute,
		EventRefreshInterval:  5 * time.Minute,
		StartupGracePeriod:    60 * time.Second,
		ModelsAPIBindAddress:  ":8082",
		// 5000 is KAITO's inference-server container port.
		ModelsAPIProbePort:         5000,
		ModelsAPIProbeTimeout:      2 * time.Second,
		ModelsAPIDeadline:          5 * time.Second,
		ModelsAPIMaxInflightProbes: 32,
	}
}

// Validate rejects tunables that would break the §1.1 Event lifecycle or the
// §1.2 model-download window.
func (c Config) Validate() error {
	if c.ResyncInterval <= 0 {
		return fmt.Errorf("resync interval must be positive, got %s", c.ResyncInterval)
	}
	if c.EventRefreshInterval <= 0 || c.EventRefreshInterval >= maxEventRefreshInterval {
		return fmt.Errorf("event refresh interval must be in (0, %s), got %s", maxEventRefreshInterval, c.EventRefreshInterval)
	}
	if c.WeightDownload.WindowDuration <= 0 {
		return fmt.Errorf("weight-download window must be positive, got %s", c.WeightDownload.WindowDuration)
	}
	if c.WeightDownload.MinMBps <= 0 {
		return fmt.Errorf("weight-download threshold must be positive, got %v MB/s", c.WeightDownload.MinMBps)
	}
	if c.ModelsAPIBindAddress != "" {
		return c.validateModelsAPI()
	}
	return nil
}

func (c Config) validateModelsAPI() error {
	if c.ModelsAPIProbePort <= 0 || c.ModelsAPIProbePort > 65535 {
		return fmt.Errorf("models API probe port must be in [1, 65535], got %d", c.ModelsAPIProbePort)
	}
	if c.ModelsAPIProbeTimeout <= 0 {
		return fmt.Errorf("models API probe timeout must be positive, got %s", c.ModelsAPIProbeTimeout)
	}
	if c.ModelsAPIDeadline <= 0 {
		return fmt.Errorf("models API deadline must be positive, got %s", c.ModelsAPIDeadline)
	}
	if c.ModelsAPIMaxInflightProbes <= 0 {
		return fmt.Errorf("models API max in-flight probes must be positive, got %d", c.ModelsAPIMaxInflightProbes)
	}
	return nil
}
