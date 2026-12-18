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
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

// proxyProberFor returns a Prober whose API server is handler, plus a pointer
// to the last request path the API server saw.
func proxyProberFor(t *testing.T, handler http.HandlerFunc) (Prober, *atomic.Value) {
	t.Helper()
	var path atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path.Store(r.URL.Path)
		handler(w, r)
	}))
	t.Cleanup(srv.Close)
	cs, err := kubernetes.NewForConfig(&rest.Config{Host: srv.URL})
	if err != nil {
		t.Fatalf("build clientset: %v", err)
	}
	return NewProxyProber(cs, 5000), &path
}

func TestProxyProberReturnsTheReportedIDs(t *testing.T) {
	p, path := proxyProberFor(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"chat-phi","object":"model"},{"id":"sql-lora"}]}`))
	})

	ids, err := p.Models(context.Background(), "team-a", "chat-phi-0-0")
	if err != nil {
		t.Fatalf("Models: %v", err)
	}
	if want := []string{"chat-phi", "sql-lora"}; !reflect.DeepEqual(ids, want) {
		t.Errorf("ids = %v, want %v", ids, want)
	}
	if got, want := path.Load(), "/api/v1/namespaces/team-a/pods/chat-phi-0-0:5000/proxy/v1/models"; got != want {
		t.Errorf("proxied path = %v, want %v", got, want)
	}
}

func TestProxyProberRejectsUnusableResponses(t *testing.T) {
	tests := map[string]http.HandlerFunc{
		"non-2xx status": func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "upstream unavailable", http.StatusServiceUnavailable)
		},
		"malformed JSON": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"data":[{"id":`))
		},
	}
	for name, handler := range tests {
		t.Run(name, func(t *testing.T) {
			p, _ := proxyProberFor(t, handler)
			if ids, err := p.Models(context.Background(), "team-a", "pod-0"); err == nil {
				t.Fatalf("want an error, got ids %v", ids)
			}
		})
	}
}

func TestProxyProberHonoursContextDeadline(t *testing.T) {
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	p, _ := proxyProberFor(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	})

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := p.Models(ctx, "team-a", "pod-0")
	if err == nil {
		t.Fatal("want an error from a hung pod")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("probe took %s; it must stop at the context deadline", elapsed)
	}
}

func TestLimiterCapsConcurrentHolders(t *testing.T) {
	const capacity, workers = 3, 20
	l := newLimiter(capacity)
	var cur, peak atomic.Int32
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			if err := l.acquire(context.Background()); err != nil {
				t.Errorf("acquire: %v", err)
				return
			}
			defer l.release()
			n := cur.Add(1)
			for {
				p := peak.Load()
				if n <= p || peak.CompareAndSwap(p, n) {
					break
				}
			}
			time.Sleep(5 * time.Millisecond)
			cur.Add(-1)
		})
	}
	wg.Wait()
	if got := peak.Load(); got > capacity {
		t.Errorf("peak concurrent holders = %d, want <= %d", got, capacity)
	}
}

func TestLimiterGivesUpAtTheDeadline(t *testing.T) {
	l := newLimiter(1)
	if err := l.acquire(context.Background()); err != nil {
		t.Fatalf("first acquire: %v", err)
	}
	defer l.release()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := l.acquire(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("acquire on a full limiter = %v, want the deadline error", err)
	}
}
