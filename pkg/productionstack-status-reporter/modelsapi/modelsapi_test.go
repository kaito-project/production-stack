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
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/prometheus/client_golang/prometheus/testutil"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/kaito-project/production-stack/pkg/productionstack-status-reporter/evaluator"
	"github.com/kaito-project/production-stack/pkg/productionstack-status-reporter/evaluator/util"
)

const (
	testNamespace  = "team-a"
	otherNamespace = "team-b"
)

var createdAt = time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)

func newScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(s))
	s.AddKnownTypeWithName(inferenceSetGVK, &unstructured.Unstructured{})
	s.AddKnownTypeWithName(inferenceSetListGVK, &unstructured.UnstructuredList{})
	return s
}

func inferenceSet(namespace, name string, created time.Time) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(inferenceSetGVK)
	u.SetNamespace(namespace)
	u.SetName(name)
	u.SetCreationTimestamp(metav1.NewTime(created))
	return u
}

func namespaceObj(name string, managed bool) *corev1.Namespace {
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}
	if managed {
		ns.Labels = map[string]string{util.ManagedByLabel: util.ManagedByValue}
	}
	return ns
}

// inferencePod is a Ready pod of the given InferenceSet at StatefulSet index
// podIndex, labelled the way KAITO labels InferenceSet pods.
func inferencePod(namespace, set, name, podIndex string, mutate ...func(*corev1.Pod)) *corev1.Pod {
	p := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: namespace,
			Name:      name,
			Labels: map[string]string{
				evaluator.LabelCreatedBy: set,
				appsv1.PodIndexLabel:     podIndex,
			},
		},
		Status: corev1.PodStatus{Conditions: []corev1.PodCondition{
			{Type: corev1.PodReady, Status: corev1.ConditionTrue},
		}},
	}
	for _, m := range mutate {
		m(p)
	}
	return p
}

// leaderPod is the Ready index-0 pod of one replica of set.
func leaderPod(namespace, set, name string, mutate ...func(*corev1.Pod)) *corev1.Pod {
	return inferencePod(namespace, set, name, "0", mutate...)
}

func notReady(p *corev1.Pod) {
	p.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionFalse}}
}

func terminating(p *corev1.Pod) {
	now := metav1.Now()
	p.DeletionTimestamp = &now
	p.Finalizers = []string{"test/hold"}
}

// answer is what the fake prober returns for one pod.
type answer struct {
	ids   []string
	err   error
	hang  bool          // block until the probe context ends
	delay time.Duration // respond after delay unless the context ends first
}

// fakeProber answers per "namespace/pod" and records every call. A pod with no
// configured answer fails, so an unexpected probe is never mistaken for a
// serving pod.
type fakeProber struct {
	mu       sync.Mutex
	answers  map[string]answer
	calls    []string
	inflight int
	peak     int
}

func newFakeProber() *fakeProber { return &fakeProber{answers: map[string]answer{}} }

func (f *fakeProber) set(namespace, pod string, a answer) *fakeProber {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.answers[namespace+"/"+pod] = a
	return f
}

func (f *fakeProber) serves(namespace, pod string, ids ...string) *fakeProber {
	return f.set(namespace, pod, answer{ids: ids})
}

func (f *fakeProber) Models(ctx context.Context, namespace, pod string) ([]string, error) {
	key := namespace + "/" + pod
	f.mu.Lock()
	f.calls = append(f.calls, key)
	f.inflight++
	f.peak = max(f.peak, f.inflight)
	a, ok := f.answers[key]
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		f.inflight--
		f.mu.Unlock()
	}()

	if !ok {
		return nil, fmt.Errorf("no answer configured for %s", key)
	}
	switch {
	case a.hang:
		<-ctx.Done()
		return nil, ctx.Err()
	case a.delay > 0:
		select {
		case <-time.After(a.delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return a.ids, a.err
}

func (f *fakeProber) probed() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

func (f *fakeProber) peakInflight() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.peak
}

func (f *fakeProber) currentInflight() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.inflight
}

// limits tunes the probe timing of a test handler; zero fields keep generous
// defaults so only tests about timing depend on it.
type limits struct {
	probeTimeout time.Duration
	deadline     time.Duration
	maxInflight  int
}

func (l limits) withDefaults() limits {
	if l.probeTimeout == 0 {
		l.probeTimeout = 2 * time.Second
	}
	if l.deadline == 0 {
		l.deadline = 5 * time.Second
	}
	if l.maxInflight == 0 {
		l.maxInflight = 32
	}
	return l
}

func newLister(t *testing.T, reader client.Reader, prober Prober, lim limits) *Lister {
	t.Helper()
	lim = lim.withDefaults()
	return NewLister(reader, ProbeConfig{Prober: prober, Timeout: lim.probeTimeout, MaxInflight: lim.maxInflight},
		logr.Discard())
}

func newHandlerWith(t *testing.T, prober Prober, lim limits, objs ...client.Object) *Handler {
	t.Helper()
	c := fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(objs...).Build()
	return NewHandler(newLister(t, c, prober, lim), lim.withDefaults().deadline, logr.Discard())
}

func newHandler(t *testing.T, prober Prober, objs ...client.Object) *Handler {
	t.Helper()
	return newHandlerWith(t, prober, limits{}, objs...)
}

// defaultObjects is two serving models in testNamespace plus an unrelated
// serving model in another managed namespace, which must never leak across.
func defaultObjects() []client.Object {
	return []client.Object{
		namespaceObj(testNamespace, true),
		namespaceObj(otherNamespace, true),
		inferenceSet(testNamespace, "chat-phi", createdAt),
		leaderPod(testNamespace, "chat-phi", "chat-phi-0-0"),
		inferenceSet(testNamespace, "code-ministral", createdAt.Add(time.Hour)),
		leaderPod(testNamespace, "code-ministral", "code-ministral-0-0"),
		inferenceSet(otherNamespace, "secret-model", createdAt),
		leaderPod(otherNamespace, "secret-model", "secret-model-0-0"),
	}
}

func defaultProber() *fakeProber {
	return newFakeProber().
		serves(testNamespace, "chat-phi-0-0", "chat-phi").
		serves(testNamespace, "code-ministral-0-0", "code-ministral").
		serves(otherNamespace, "secret-model-0-0", "secret-model")
}

func defaultHandler(t *testing.T) *Handler {
	t.Helper()
	return newHandler(t, defaultProber(), defaultObjects()...)
}

func do(h *Handler, method, path, namespace string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, nil)
	if namespace != "" {
		req.Header.Set(NamespaceHeader, namespace)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func listIDs(t *testing.T, h *Handler, namespace string) []string {
	t.Helper()
	rec := do(h, http.MethodGet, ListPath, namespace)
	if rec.Code != http.StatusOK {
		t.Fatalf("list status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	var ids []string
	for _, m := range decodeList(t, rec).Data {
		ids = append(ids, m.ID)
	}
	return ids
}

func decodeList(t *testing.T, rec *httptest.ResponseRecorder) ModelList {
	t.Helper()
	var got ModelList
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode list: %v (body=%s)", err, rec.Body.String())
	}
	return got
}

func decodeError(t *testing.T, rec *httptest.ResponseRecorder) errorBody {
	t.Helper()
	var got errorBody
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode error: %v (body=%s)", err, rec.Body.String())
	}
	return got
}

func failures(reason string) float64 {
	return testutil.ToFloat64(probeFailures.WithLabelValues(reason))
}

// eventually polls cond for up to two seconds. Probes abandoned at a deadline
// finish, and are counted, just after the response is written.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for end := time.Now().Add(2 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if cond() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestListReturnsServingModelsSortedByID(t *testing.T) {
	rec := do(defaultHandler(t), http.MethodGet, ListPath, testNamespace)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", ct)
	}

	got := decodeList(t, rec)
	if got.Object != "list" {
		t.Errorf("object = %q, want list", got.Object)
	}
	if len(got.Data) != 2 {
		t.Fatalf("got %d models, want 2: %+v", len(got.Data), got.Data)
	}
	if got.Data[0].ID != "chat-phi" || got.Data[1].ID != "code-ministral" {
		t.Errorf("models not sorted by id: %+v", got.Data)
	}
	first := got.Data[0]
	if first.Object != "model" || first.OwnedBy != "kaito" {
		t.Errorf("unexpected object/owned_by: %+v", first)
	}
	if first.Created != createdAt.Unix() {
		t.Errorf("created = %d, want the InferenceSet creation time %d", first.Created, createdAt.Unix())
	}
}

// A deployment is listed only when a leader pod proves it serving right now;
// every other state leaves it out. "live" is a serving control deployment that
// must stay listed in every case.
func TestListOmitsDeploymentsNotProvenServing(t *testing.T) {
	tests := []struct {
		name   string
		pods   []client.Object
		prober func(*fakeProber)
	}{
		{name: "no pods (starting or scaled to zero)"},
		{
			name:   "probe fails",
			pods:   []client.Object{leaderPod(testNamespace, "parked", "parked-0-0")},
			prober: func(f *fakeProber) { f.set(testNamespace, "parked-0-0", answer{err: errors.New("503")}) },
		},
		{
			name:   "pod does not report the deployment",
			pods:   []client.Object{leaderPod(testNamespace, "parked", "parked-0-0")},
			prober: func(f *fakeProber) { f.serves(testNamespace, "parked-0-0", "some-other-model") },
		},
		{
			name:   "pod reports no models",
			pods:   []client.Object{leaderPod(testNamespace, "parked", "parked-0-0")},
			prober: func(f *fakeProber) { f.serves(testNamespace, "parked-0-0") },
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			prober := newFakeProber().serves(testNamespace, "live-0-0", "live")
			if tc.prober != nil {
				tc.prober(prober)
			}
			objs := append([]client.Object{
				namespaceObj(testNamespace, true),
				inferenceSet(testNamespace, "live", createdAt),
				leaderPod(testNamespace, "live", "live-0-0"),
				inferenceSet(testNamespace, "parked", createdAt),
			}, tc.pods...)

			if got := listIDs(t, newHandler(t, prober, objs...), testNamespace); !slices.Equal(got, []string{"live"}) {
				t.Errorf("listed %v, want only [live]", got)
			}
		})
	}
}

// Only a Ready, non-terminating index-0 pod can answer for its deployment;
// any other pod must not be probed even if it would claim to serve.
func TestOnlyReadyLeaderPodsAreProbed(t *testing.T) {
	tests := map[string]*corev1.Pod{
		"not ready":   leaderPod(testNamespace, "chat-phi", "chat-phi-0-0", notReady),
		"terminating": leaderPod(testNamespace, "chat-phi", "chat-phi-0-0", terminating),
		"worker pod":  inferencePod(testNamespace, "chat-phi", "chat-phi-0-1", "1"),
	}
	for name, pod := range tests {
		t.Run(name, func(t *testing.T) {
			prober := newFakeProber().serves(testNamespace, pod.Name, "chat-phi")
			h := newHandler(t, prober,
				namespaceObj(testNamespace, true),
				inferenceSet(testNamespace, "chat-phi", createdAt),
				pod,
			)

			if got := listIDs(t, h, testNamespace); len(got) != 0 {
				t.Errorf("listed %v, want nothing", got)
			}
			if rec := do(h, http.MethodGet, ListPath+"/chat-phi", testNamespace); rec.Code != http.StatusNotFound {
				t.Errorf("retrieve status = %d, want 404", rec.Code)
			}
			if calls := prober.probed(); len(calls) != 0 {
				t.Errorf("probed %v, want no probes", calls)
			}
		})
	}
}

// A pod may serve more IDs than the deployment's own (e.g. adapters it loads);
// the deployment is still listed, by its own ID only.
func TestListIgnoresExtraIDsAPodReports(t *testing.T) {
	prober := newFakeProber().serves(testNamespace, "chat-phi-0-0", "chat-phi", "sql-lora", "chat-phi/sql-lora")
	h := newHandler(t, prober,
		namespaceObj(testNamespace, true),
		inferenceSet(testNamespace, "chat-phi", createdAt),
		leaderPod(testNamespace, "chat-phi", "chat-phi-0-0"),
	)

	if got := listIDs(t, h, testNamespace); !slices.Equal(got, []string{"chat-phi"}) {
		t.Errorf("listed %v, want [chat-phi]", got)
	}
}

func TestListEmptyNamespaceReturnsEmptyArrayNotNull(t *testing.T) {
	h := newHandler(t, newFakeProber(), namespaceObj(testNamespace, true))
	rec := do(h, http.MethodGet, ListPath, testNamespace)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if body := strings.TrimSpace(rec.Body.String()); !strings.Contains(body, `"data":[]`) {
		t.Errorf("body = %s, want an empty JSON array for data", body)
	}
}

func TestRetrieveReturnsBareObjectMatchingTheListEntry(t *testing.T) {
	h := defaultHandler(t)

	listed := decodeList(t, do(h, http.MethodGet, ListPath, testNamespace)).Data[0]

	rec := do(h, http.MethodGet, ListPath+"/chat-phi", testNamespace)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), `"data"`) {
		t.Errorf("retrieve must not wrap the model in a list envelope: %s", rec.Body.String())
	}

	var got Model
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode model: %v", err)
	}
	if got != listed {
		t.Errorf("retrieve = %+v, list entry = %+v; they must agree", got, listed)
	}
}

// A deployment that exists but is not serving is "not found", exactly as the
// listing leaves it out.
func TestRetrieveDeploymentNotServingReturnsModelNotFound(t *testing.T) {
	prober := newFakeProber().set(testNamespace, "chat-phi-0-0", answer{err: errors.New("connection refused")})
	h := newHandler(t, prober,
		namespaceObj(testNamespace, true),
		inferenceSet(testNamespace, "chat-phi", createdAt),
		leaderPod(testNamespace, "chat-phi", "chat-phi-0-0"),
	)

	rec := do(h, http.MethodGet, ListPath+"/chat-phi", testNamespace)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 (body=%s)", rec.Code, rec.Body.String())
	}
	if got := decodeError(t, rec).Error.Code; got != "model_not_found" {
		t.Errorf("error code = %q, want model_not_found", got)
	}
}

// IDs that cannot name a deployment are answered without touching any pod.
func TestRetrieveIDsThatCannotNameADeploymentAreNotFoundWithoutProbing(t *testing.T) {
	paths := map[string]string{
		"unknown deployment":            ListPath + "/nope",
		"deployment/adapter":            ListPath + "/chat-phi/sql-lora",
		"percent-encoded slash":         ListPath + "/chat-phi%2Fsql-lora",
		"uppercase deployment name":     ListPath + "/CHAT-PHI",
		"trailing slash after the name": ListPath + "/chat-phi/",
	}
	for name, path := range paths {
		t.Run(name, func(t *testing.T) {
			prober := defaultProber()
			rec := do(newHandler(t, prober, defaultObjects()...), http.MethodGet, path, testNamespace)

			if rec.Code != http.StatusNotFound {
				t.Fatalf("status = %d, want 404 (body=%s)", rec.Code, rec.Body.String())
			}
			if src := rec.Header().Get(errorSourceHeader); src != errorSourceValue {
				t.Errorf("%s = %q, want %q", errorSourceHeader, src, errorSourceValue)
			}
			got := decodeError(t, rec)
			if got.Error.Code != "model_not_found" || got.Error.Type != "invalid_request_error" {
				t.Errorf("unexpected error envelope: %+v", got.Error)
			}
			if got.Error.Param == nil || *got.Error.Param != "model" {
				t.Errorf("param = %v, want \"model\"", got.Error.Param)
			}
			if calls := prober.probed(); len(calls) != 0 {
				t.Errorf("probed %v, want no probes", calls)
			}
		})
	}
}

func TestRetrieveProbesOnlyTheNamedDeployment(t *testing.T) {
	prober := defaultProber()
	rec := do(newHandler(t, prober, defaultObjects()...), http.MethodGet, ListPath+"/chat-phi", testNamespace)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	if calls := prober.probed(); !slices.Equal(calls, []string{testNamespace + "/chat-phi-0-0"}) {
		t.Errorf("probed %v, want only the chat-phi leader", calls)
	}
}

// Namespace isolation is the security boundary of this endpoint: a model in
// another namespace must be indistinguishable from one that does not exist.
func TestRetrieveCannotReachAnotherNamespace(t *testing.T) {
	prober := defaultProber()
	rec := do(newHandler(t, prober, defaultObjects()...), http.MethodGet, ListPath+"/secret-model", testNamespace)

	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 for a model owned by another namespace", rec.Code)
	}
	if decodeError(t, rec).Error.Code != "model_not_found" {
		t.Errorf("cross-namespace lookup must not reveal a distinct error code")
	}
	if calls := prober.probed(); len(calls) != 0 {
		t.Errorf("probed %v, want no probes", calls)
	}
}

// The same deployment name in two namespaces: only the caller's own pods are
// probed and listed.
func TestListIsScopedToTheInjectedNamespace(t *testing.T) {
	prober := newFakeProber().
		serves(testNamespace, "chat-0-0", "chat").
		serves(otherNamespace, "chat-0-0", "chat")
	h := newHandler(t, prober,
		namespaceObj(testNamespace, true),
		namespaceObj(otherNamespace, true),
		inferenceSet(testNamespace, "chat", createdAt),
		leaderPod(testNamespace, "chat", "chat-0-0"),
		inferenceSet(otherNamespace, "chat", createdAt),
		leaderPod(otherNamespace, "chat", "chat-0-0"),
		inferenceSet(otherNamespace, "only-in-b", createdAt),
		leaderPod(otherNamespace, "only-in-b", "only-in-b-0-0"),
	)

	if got := listIDs(t, h, testNamespace); !slices.Equal(got, []string{"chat"}) {
		t.Errorf("listed %v, want [chat]", got)
	}
	if calls := prober.probed(); !slices.Equal(calls, []string{testNamespace + "/chat-0-0"}) {
		t.Errorf("probed %v, want only %s pods", calls, testNamespace)
	}
}

// One deployment that never answers costs at most the request deadline and
// does not hide the others.
func TestSlowDeploymentDoesNotHideTheOthers(t *testing.T) {
	const deadline = 300 * time.Millisecond
	prober := newFakeProber().
		set(testNamespace, "stuck-0-0", answer{hang: true}).
		serves(testNamespace, "live-0-0", "live")
	h := newHandlerWith(t, prober, limits{probeTimeout: deadline, deadline: deadline},
		namespaceObj(testNamespace, true),
		inferenceSet(testNamespace, "stuck", createdAt),
		leaderPod(testNamespace, "stuck", "stuck-0-0"),
		inferenceSet(testNamespace, "live", createdAt),
		leaderPod(testNamespace, "live", "live-0-0"),
	)

	start := time.Now()
	got := listIDs(t, h, testNamespace)
	if elapsed := time.Since(start); elapsed > deadline+time.Second {
		t.Errorf("response took %s, want it bounded by the %s deadline", elapsed, deadline)
	}
	if !slices.Equal(got, []string{"live"}) {
		t.Errorf("listed %v, want [live]", got)
	}
}

// With a hung leader and a healthy one in the same deployment, the healthy one
// must be heard even when a single probe may take the whole deadline.
func TestHungLeaderDoesNotHideAHealthySibling(t *testing.T) {
	const deadline = 300 * time.Millisecond
	prober := newFakeProber().
		set(testNamespace, "chat-0-0", answer{hang: true}).
		serves(testNamespace, "chat-1-0", "chat")
	h := newHandlerWith(t, prober, limits{probeTimeout: deadline, deadline: deadline},
		namespaceObj(testNamespace, true),
		inferenceSet(testNamespace, "chat", createdAt),
		leaderPod(testNamespace, "chat", "chat-0-0"),
		leaderPod(testNamespace, "chat", "chat-1-0"),
	)

	if got := listIDs(t, h, testNamespace); !slices.Equal(got, []string{"chat"}) {
		t.Errorf("listed %v, want [chat]", got)
	}
	if rec := do(h, http.MethodGet, ListPath+"/chat", testNamespace); rec.Code != http.StatusOK {
		t.Errorf("retrieve status = %d, want 200", rec.Code)
	}
}

// Every request reflects the pods' answers at that moment; nothing is reused
// from an earlier request.
func TestEveryRequestProbesAfresh(t *testing.T) {
	prober := newFakeProber().serves(testNamespace, "chat-0-0", "chat")
	h := newHandler(t, prober,
		namespaceObj(testNamespace, true),
		inferenceSet(testNamespace, "chat", createdAt),
		leaderPod(testNamespace, "chat", "chat-0-0"),
	)

	if got := listIDs(t, h, testNamespace); !slices.Equal(got, []string{"chat"}) {
		t.Fatalf("first list = %v, want [chat]", got)
	}
	prober.set(testNamespace, "chat-0-0", answer{err: errors.New("crashed")})
	if got := listIDs(t, h, testNamespace); len(got) != 0 {
		t.Errorf("second list = %v, want nothing once the pod stops serving", got)
	}
	if calls := prober.probed(); len(calls) != 2 {
		t.Errorf("probed %d times, want 2", len(calls))
	}
}

func TestConcurrentRequestsShareTheProbeCap(t *testing.T) {
	const maxInflight, sets, requests = 2, 6, 4
	prober := newFakeProber()
	objs := []client.Object{namespaceObj(testNamespace, true)}
	for i := range sets {
		name := fmt.Sprintf("m%d", i)
		objs = append(objs, inferenceSet(testNamespace, name, createdAt), leaderPod(testNamespace, name, name+"-0-0"))
		prober.set(testNamespace, name+"-0-0", answer{ids: []string{name}, delay: 20 * time.Millisecond})
	}
	h := newHandlerWith(t, prober, limits{maxInflight: maxInflight}, objs...)

	var wg sync.WaitGroup
	for range requests {
		wg.Go(func() {
			if got := listIDs(t, h, testNamespace); len(got) != sets {
				t.Errorf("listed %v, want all %d deployments", got, sets)
			}
		})
	}
	wg.Wait()
	if peak := prober.peakInflight(); peak > maxInflight {
		t.Errorf("peak concurrent probes = %d, want <= %d", peak, maxInflight)
	}
}

// Probe failures are an expected runtime state: the response stays 200 with
// the deployment omitted, and each failure is counted by reason.
func TestProbeFailuresAreCountedByReason(t *testing.T) {
	objs := []client.Object{
		namespaceObj(testNamespace, true),
		inferenceSet(testNamespace, "broken", createdAt),
		leaderPod(testNamespace, "broken", "broken-0-0"),
		inferenceSet(testNamespace, "other", createdAt),
		leaderPod(testNamespace, "other", "other-0-0"),
	}
	tests := []struct {
		reason string
		answer answer
	}{
		{reasonError, answer{err: errors.New("bad gateway")}},
		{reasonIncomplete, answer{ids: []string{"other"}}},
		{reasonTimeout, answer{hang: true}},
	}
	for _, tc := range tests {
		t.Run(tc.reason, func(t *testing.T) {
			prober := newFakeProber().set(testNamespace, "broken-0-0", tc.answer).serves(testNamespace, "other-0-0", "other")
			h := newHandlerWith(t, prober, limits{probeTimeout: 100 * time.Millisecond}, objs...)
			before := failures(tc.reason)

			if got := listIDs(t, h, testNamespace); !slices.Equal(got, []string{"other"}) {
				t.Errorf("listed %v, want [other]", got)
			}
			eventually(t, "the failure to be counted", func() bool { return failures(tc.reason) == before+1 })
		})
	}
}

// A request that cannot get a probe slot before its deadline omits the
// deployment and counts the probe as over budget.
func TestProbeWithoutASlotBeforeTheDeadlineCountsAsBudget(t *testing.T) {
	prober := newFakeProber().
		set(testNamespace, "hog-0-0", answer{hang: true}).
		serves(testNamespace, "chat-0-0", "chat")
	c := fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(
		namespaceObj(testNamespace, true),
		inferenceSet(testNamespace, "hog", createdAt),
		leaderPod(testNamespace, "hog", "hog-0-0"),
		inferenceSet(testNamespace, "chat", createdAt),
		leaderPod(testNamespace, "chat", "chat-0-0"),
	).Build()
	lister := newLister(t, c, prober, limits{probeTimeout: time.Minute, maxInflight: 1})

	// Hold the only slot with a request whose deadline outlives the test.
	hogCtx, release := context.WithCancel(context.Background())
	hogDone := make(chan struct{})
	go func() {
		defer close(hogDone)
		req := httptest.NewRequest(http.MethodGet, ListPath+"/hog", nil).WithContext(hogCtx)
		req.Header.Set(NamespaceHeader, testNamespace)
		NewHandler(lister, time.Minute, logr.Discard()).ServeHTTP(httptest.NewRecorder(), req)
	}()
	t.Cleanup(func() { release(); <-hogDone })
	eventually(t, "the hog to take the slot", func() bool { return prober.currentInflight() == 1 })

	before := failures(reasonBudget)
	rec := do(NewHandler(lister, 100*time.Millisecond, logr.Discard()), http.MethodGet, ListPath+"/chat", testNamespace)

	if rec.Code != http.StatusNotFound {
		t.Errorf("status = %d, want 404 when the deployment cannot be probed in time", rec.Code)
	}
	eventually(t, "the budget failure to be counted", func() bool { return failures(reasonBudget) == before+1 })
	if slices.Contains(prober.probed(), testNamespace+"/chat-0-0") {
		t.Error("the chat leader was probed without a slot")
	}
}

func TestRequestErrors(t *testing.T) {
	tests := []struct {
		name      string
		method    string
		path      string
		namespace string
		status    int
		code      string
	}{
		{"empty model id", http.MethodGet, ListPath + "/", testNamespace, http.StatusBadRequest, "invalid_model_id"},
		{"missing namespace header", http.MethodGet, ListPath, "", http.StatusBadRequest, "invalid_gateway_namespace"},
		{"malformed namespace header", http.MethodGet, ListPath, "../kube-system", http.StatusBadRequest, "invalid_gateway_namespace"},
		{"unmanaged namespace", http.MethodGet, ListPath, "kube-system", http.StatusNotFound, "namespace_not_found"},
		{"unknown namespace", http.MethodGet, ListPath, "ghost", http.StatusNotFound, "namespace_not_found"},
		{"sibling path is not swallowed", http.MethodGet, "/v1/modelsfoo", testNamespace, http.StatusNotFound, "unknown_url"},
		{"post to list", http.MethodPost, ListPath, testNamespace, http.StatusMethodNotAllowed, "method_not_allowed"},
		{"delete to retrieve", http.MethodDelete, ListPath + "/chat-phi", testNamespace, http.StatusMethodNotAllowed, "method_not_allowed"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := newHandler(t, defaultProber(),
				namespaceObj(testNamespace, true),
				namespaceObj("kube-system", false),
				inferenceSet(testNamespace, "chat-phi", createdAt),
				leaderPod(testNamespace, "chat-phi", "chat-phi-0-0"),
			)
			rec := do(h, tc.method, tc.path, tc.namespace)

			if rec.Code != tc.status {
				t.Fatalf("status = %d, want %d (body=%s)", rec.Code, tc.status, rec.Body.String())
			}
			if got := decodeError(t, rec).Error.Code; got != tc.code {
				t.Errorf("error code = %q, want %q", got, tc.code)
			}
		})
	}
}

func TestMethodNotAllowedAdvertisesGet(t *testing.T) {
	rec := do(defaultHandler(t), http.MethodPost, ListPath, testNamespace)

	if allow := rec.Header().Get("Allow"); allow != http.MethodGet {
		t.Errorf("Allow = %q, want GET", allow)
	}
}

// Every replica must serve the endpoint: it sits behind a Service, so a
// leader-only runnable would turn non-leader pods into black-hole endpoints.
func TestServerDoesNotRequireLeaderElection(t *testing.T) {
	if (&Server{}).NeedLeaderElection() {
		t.Fatal("models API must run on every replica")
	}
}

// A failing cache read must surface as a retryable 503 rather than a 500, so
// clients back off instead of treating it as a permanent error. It is distinct
// from a probe failure, which is a normal 200 without the deployment.
func TestCacheReadFailureIsRetryable(t *testing.T) {
	base := fake.NewClientBuilder().WithScheme(newScheme(t)).
		WithObjects(namespaceObj(testNamespace, true)).Build()
	unreadable := listErrReader{
		Reader: base,
		err:    &meta.NoKindMatchError{GroupKind: inferenceSetGVK.GroupKind()},
	}
	h := NewHandler(newLister(t, unreadable, newFakeProber(), limits{}), 5*time.Second, logr.Discard())

	rec := do(h, http.MethodGet, ListPath, testNamespace)

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 (body=%s)", rec.Code, rec.Body.String())
	}
	if got := decodeError(t, rec).Error.Code; got != "models_api_unavailable" {
		t.Errorf("error code = %q, want models_api_unavailable", got)
	}
}

// listErrReader fails every List. The fake client cannot express this: it
// returns an empty list for a type its scheme does not know.
type listErrReader struct {
	client.Reader
	err error
}

func (r listErrReader) List(context.Context, client.ObjectList, ...client.ListOption) error {
	return r.err
}
