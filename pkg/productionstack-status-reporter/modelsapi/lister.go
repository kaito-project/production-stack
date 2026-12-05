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

// Package modelsapi serves the OpenAI-compatible model discovery surface
// (`GET /v1/models` and `GET /v1/models/{id}`) for every modelharness-managed
// workload namespace. The listing is assembled from the KAITO InferenceSets in
// the caller's own namespace, so the `id` clients discover is exactly the value
// they send in the `model` field of an inference request.
//
// The listing is live and best-effort: a deployment is listed only while one of
// its Ready leader pods reports it in its own `GET /v1/models`, checked on every
// request within a deadline. An omitted ID may only be temporarily unreachable.
package modelsapi

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/selection"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/kaito-project/production-stack/pkg/productionstack-status-reporter/evaluator"
	"github.com/kaito-project/production-stack/pkg/productionstack-status-reporter/evaluator/util"
	"github.com/kaito-project/production-stack/pkg/util/kube"
)

// KAITO types are not vendored, so they are read as unstructured. The version
// matches the one the rest of the reporter already consumes.
var (
	inferenceSetGVK     = schema.GroupVersionKind{Group: "kaito.sh", Version: "v1beta1", Kind: "InferenceSet"}
	inferenceSetListGVK = schema.GroupVersionKind{Group: "kaito.sh", Version: "v1beta1", Kind: "InferenceSetList"}
)

// OpenAI response constants. ownedBy deliberately names the platform rather
// than the serving engine: this is an aggregated view over a namespace, not a
// single model server's self-description.
const (
	objectList  = "list"
	objectModel = "model"
	ownedBy     = "kaito"
)

// leaderPodIndex is the StatefulSet pod index that serves the inference API;
// in a multi-node KAITO replica the other pods run no HTTP server.
const leaderPodIndex = "0"

// errSiblingServed cancels the remaining probes of a deployment once one of
// its leader pods has proven it serving; those cancellations are not failures.
var errSiblingServed = errors.New("another leader pod already proved the deployment serving")

// Model is one entry of an OpenAI-compatible model listing. ID is the
// InferenceSet name, which is also the `X-Gateway-Model-Name` value the
// per-deployment HTTPRoute matches — discovery and invocation therefore agree.
//
// The field set is exactly the one OpenAI's own models API returns. vLLM's
// extra fields (root/parent/permission/max_model_len) are deliberately omitted:
// OpenAI dropped the first three years ago, and max_model_len is not derivable
// from any Kubernetes object the reporter watches.
type Model struct {
	ID      string `json:"id"`
	Object  string `json:"object"`
	Created int64  `json:"created"`
	OwnedBy string `json:"owned_by"`
}

// ModelList is the OpenAI-compatible `GET /v1/models` response envelope.
type ModelList struct {
	Object string  `json:"object"`
	Data   []Model `json:"data"`
}

// ProbeConfig configures how a Lister proves a deployment is serving.
type ProbeConfig struct {
	Prober Prober
	// Timeout bounds a single leader-pod probe.
	Timeout time.Duration
	// MaxInflight caps concurrent probes across all requests the Lister serves.
	MaxInflight int
}

// Lister answers model-discovery queries from an informer-backed cache; only
// the leader-pod probes reach the cluster.
type Lister struct {
	reader       client.Reader
	prober       Prober
	probeTimeout time.Duration
	limiter      limiter
	log          logr.Logger
}

// NewLister builds a Lister over reader, which is expected to be an
// informer-backed cache so request handling never lists from the API server.
func NewLister(reader client.Reader, probes ProbeConfig, log logr.Logger) *Lister {
	return &Lister{
		reader:       reader,
		prober:       probes.Prober,
		probeTimeout: probes.Timeout,
		limiter:      newLimiter(probes.MaxInflight),
		log:          log,
	}
}

// LeaderPodSelector selects the leader pod of every KAITO InferenceSet replica.
// The reporter's Pod cache holds only these pods.
func LeaderPodSelector() labels.Selector {
	createdBy, err := labels.NewRequirement(evaluator.LabelCreatedBy, selection.Exists, nil)
	utilruntime.Must(err)
	leader, err := labels.NewRequirement(appsv1.PodIndexLabel, selection.Equals, []string{leaderPodIndex})
	utilruntime.Must(err)
	return labels.NewSelector().Add(*createdBy, *leader)
}

// NamespaceManaged reports whether name is a workload namespace provisioned by
// charts/modelharness. Namespaces outside that set are not served, so the
// endpoint cannot be used to enumerate unrelated parts of the cluster.
func (l *Lister) NamespaceManaged(ctx context.Context, name string) (bool, error) {
	ns := &corev1.Namespace{}
	err := l.reader.Get(ctx, client.ObjectKey{Name: name}, ns)
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("get namespace %s: %w", name, err)
	}
	return ns.Labels[util.ManagedByLabel] == util.ManagedByValue, nil
}

// List returns the models currently served in namespace, sorted by ID. It probes
// deployments concurrently so one slow deployment cannot hide the others.
func (l *Lister) List(ctx context.Context, namespace string) ([]Model, error) {
	sets := &unstructured.UnstructuredList{}
	sets.SetGroupVersionKind(inferenceSetListGVK)
	if err := l.reader.List(ctx, sets, client.InNamespace(namespace)); err != nil {
		return nil, fmt.Errorf("list InferenceSets in %s: %w", namespace, err)
	}
	leaders, err := l.leaderPods(ctx, namespace)
	if err != nil {
		return nil, err
	}

	served := make([]bool, len(sets.Items))
	var wg sync.WaitGroup
	for i := range sets.Items {
		pods := leaders[sets.Items[i].GetName()]
		wg.Go(func() {
			served[i] = l.serving(ctx, namespace, expectedIDs(&sets.Items[i]), pods)
		})
	}
	wg.Wait()

	models := make([]Model, 0, len(sets.Items))
	for i := range sets.Items {
		if served[i] {
			models = append(models, modelFor(&sets.Items[i]))
		}
	}
	sort.Slice(models, func(i, j int) bool { return models[i].ID < models[j].ID })
	return models, nil
}

// Get returns the model named id in namespace if it is currently served. Only
// that deployment is probed.
func (l *Lister) Get(ctx context.Context, namespace, id string) (Model, bool, error) {
	set := &unstructured.Unstructured{}
	set.SetGroupVersionKind(inferenceSetGVK)
	err := l.reader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: id}, set)
	if apierrors.IsNotFound(err) {
		return Model{}, false, nil
	}
	if err != nil {
		return Model{}, false, fmt.Errorf("get InferenceSet %s/%s: %w", namespace, id, err)
	}
	leaders, err := l.leaderPods(ctx, namespace)
	if err != nil {
		return Model{}, false, err
	}
	if !l.serving(ctx, namespace, expectedIDs(set), leaders[id]) {
		return Model{}, false, nil
	}
	return modelFor(set), true, nil
}

// expectedIDs lists the IDs a leader pod must report; extra IDs are ignored.
func expectedIDs(set *unstructured.Unstructured) []string {
	return []string{set.GetName()}
}

// leaderPods returns namespace's Ready, non-terminating leader pods by InferenceSet.
func (l *Lister) leaderPods(ctx context.Context, namespace string) (map[string][]string, error) {
	pods := &corev1.PodList{}
	if err := l.reader.List(ctx, pods, client.InNamespace(namespace),
		client.MatchingLabelsSelector{Selector: LeaderPodSelector()}); err != nil {
		return nil, fmt.Errorf("list leader pods in %s: %w", namespace, err)
	}
	byOwner := make(map[string][]string)
	for i := range pods.Items {
		p := &pods.Items[i]
		if p.DeletionTimestamp != nil {
			continue
		}
		if ready := kube.PodReadyCondition(p); ready == nil || ready.Status != corev1.ConditionTrue {
			continue
		}
		owner := p.Labels[evaluator.LabelCreatedBy]
		byOwner[owner] = append(byOwner[owner], p.Name)
	}
	return byOwner, nil
}

// serving probes pods concurrently, so a hung leader cannot starve a healthy one.
func (l *Lister) serving(ctx context.Context, namespace string, expected, pods []string) bool {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(errSiblingServed)

	results := make(chan bool, len(pods))
	for _, pod := range pods {
		go func() { results <- l.probe(ctx, namespace, pod, expected) }()
	}
	for range pods {
		select {
		case ok := <-results:
			if ok {
				return true
			}
		case <-ctx.Done():
			return false
		}
	}
	return false
}

// probe reports whether pod serves every expected ID.
func (l *Lister) probe(ctx context.Context, namespace, pod string, expected []string) bool {
	if err := l.limiter.acquire(ctx); err != nil {
		l.recordFailure(ctx, namespace, pod, reasonBudget, err)
		return false
	}
	defer l.limiter.release()

	probeCtx, cancel := context.WithTimeout(ctx, l.probeTimeout)
	defer cancel()
	ids, err := l.prober.Models(probeCtx, namespace, pod)
	if err != nil {
		reason := reasonError
		if probeCtx.Err() != nil {
			reason = reasonTimeout
		}
		l.recordFailure(ctx, namespace, pod, reason, err)
		return false
	}
	if missing := missingIDs(ids, expected); len(missing) > 0 {
		l.recordFailure(ctx, namespace, pod, reasonIncomplete,
			fmt.Errorf("pod does not serve %v", missing))
		return false
	}
	return true
}

func (l *Lister) recordFailure(ctx context.Context, namespace, pod, reason string, err error) {
	if errors.Is(context.Cause(ctx), errSiblingServed) {
		return
	}
	probeFailures.WithLabelValues(reason).Inc()
	l.log.V(1).Info("models API probe failed",
		"namespace", namespace, "pod", pod, "reason", reason, "error", err.Error())
}

func missingIDs(reported, expected []string) []string {
	have := make(map[string]struct{}, len(reported))
	for _, id := range reported {
		have[id] = struct{}{}
	}
	var missing []string
	for _, id := range expected {
		if _, ok := have[id]; !ok {
			missing = append(missing, id)
		}
	}
	return missing
}

// modelFor projects an InferenceSet onto the OpenAI model shape. Created is the
// InferenceSet's creation time, which — unlike vLLM's process start time —
// stays stable across restarts.
func modelFor(set *unstructured.Unstructured) Model {
	m := Model{
		ID:      set.GetName(),
		Object:  objectModel,
		OwnedBy: ownedBy,
	}
	if created := set.GetCreationTimestamp(); !created.IsZero() {
		m.Created = created.Unix()
	}
	return m
}
