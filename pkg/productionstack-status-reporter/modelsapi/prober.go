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

package modelsapi

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/prometheus/client_golang/prometheus"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
)

// Probe failure reasons, the values of the failure metric's reason label.
const (
	reasonTimeout    = "timeout"
	reasonError      = "error"
	reasonIncomplete = "incomplete"
	// reasonBudget: no probe slot freed up before the request deadline.
	reasonBudget = "budget"
)

// probeFailures has no namespace or pod label to keep cardinality fixed; the
// reporter's verbose log names the pod of each failure.
var probeFailures = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "productionstack_models_api_probe_failures_total",
	Help: "Leader-pod probes by the models API that failed to prove a deployment serving, by reason.",
}, []string{"reason"})

func init() {
	metrics.Registry.MustRegister(probeFailures)
}

// Prober asks one inference pod which model IDs it currently serves.
type Prober interface {
	Models(ctx context.Context, namespace, pod string) ([]string, error)
}

// proxyProber goes through the API-server pods/proxy subresource, so the
// reporter needs no direct network path to workload pods.
type proxyProber struct {
	clientset kubernetes.Interface
	port      int
}

// NewProxyProber returns a Prober that reaches the inference server on port.
func NewProxyProber(clientset kubernetes.Interface, port int) Prober {
	return &proxyProber{clientset: clientset, port: port}
}

func (p *proxyProber) Models(ctx context.Context, namespace, pod string) ([]string, error) {
	raw, err := p.clientset.CoreV1().RESTClient().Get().
		Namespace(namespace).
		Resource("pods").
		SubResource("proxy").
		Name(fmt.Sprintf("%s:%d", pod, p.port)).
		Suffix("v1", "models").
		Do(ctx).
		Raw()
	if err != nil {
		return nil, err
	}
	var resp struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, fmt.Errorf("decode models response: %w", err)
	}
	ids := make([]string, 0, len(resp.Data))
	for _, m := range resp.Data {
		ids = append(ids, m.ID)
	}
	return ids, nil
}

// limiter caps concurrent probes per replica, bounding API-server proxy load.
type limiter chan struct{}

func newLimiter(n int) limiter { return make(limiter, n) }

// acquire takes a slot, or returns ctx's error if none frees up first.
func (l limiter) acquire(ctx context.Context) error {
	select {
	case l <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (l limiter) release() { <-l }
