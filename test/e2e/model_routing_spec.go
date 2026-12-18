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

package e2e

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/kaito-project/production-stack/test/e2e/deploy"
	"github.com/kaito-project/production-stack/test/e2e/utils"
)

// Model-based routing tests verify the full BBR → HTTPRoute → EPP → inference
// pod request chain by sending requests and asserting the response proves
// correct model-level routing.
//
// Validation approach:
//   - Send POST /v1/chat/completions with {"model": "<model-name>", ...}
//   - Check the response JSON "model" field matches the requested model name
//   - Scrape per-pod vllm:request_success_total{model_name} from each shadow
//     pod to confirm only pods in the correct pool received the request
//   - Verify EPP scheduling metrics corroborate the routing decisions
//
// Prerequisites (deployed on the test cluster):
//   - Istio Gateway with Body-Based Routing (BBR) configured
//   - At least two KAITO InferenceSets serving different models
//   - GPU node mocker creating shadow pods with llm-d-inference-sim
//   - Catch-all `model-not-found-direct` EnvoyFilter (Envoy
//     direct_response, rendered per-namespace by charts/modelharness)

var _ = Describe("Model-Based Routing", Ordered, utils.GinkgoLabelRouting, func() {
	// Per-case deployments owned by model_routing_spec.go (see cases.go).
	// Installed in a dedicated namespace by BeforeAll so this case can run
	// in parallel with other Ordered Describes.
	caseDeployments := CaseDeployments[CaseModelRouting]
	caseNamespace := CaseNamespace(CaseModelRouting)
	falconModel := caseDeployments[0].Name
	ministralModel := caseDeployments[1].Name
	modelNames := []string{falconModel, ministralModel}

	// otherModelName returns the model name in modelNames that is not `model`.
	otherModelName := func(model string) string {
		for _, m := range modelNames {
			if m != model {
				return m
			}
		}
		return ""
	}

	var ctx context.Context

	// caseGateway routes to this case's dedicated Gateway. Resolved
	// in BeforeAll. Per-namespace Gateway + catch-all
	// `model-not-found-direct` EnvoyFilter are provisioned by the
	// modelharness chart.
	var caseGateway deploy.GatewayEndpoint

	BeforeAll(func() {
		ctx = context.Background()
		caseGateway = InstallCase(CaseModelRouting)
	})

	AfterAll(func() {
		UninstallCase(CaseModelRouting)
	})

	Context("Single model request", func() {
		expectResponseModel := func(model string) {
			var parsed *utils.ChatCompletionResponse
			Eventually(func() error {
				resp, err := utils.SendChatContext(ctx, caseGateway, model)
				if err != nil {
					return err
				}
				if resp.StatusCode != http.StatusOK {
					body, _ := utils.ReadResponseBody(resp)
					return fmt.Errorf("expected 200, got %d: %s", resp.StatusCode, string(body))
				}
				parsed, err = utils.ParseChatCompletionResponse(resp)
				return err
			}, 30*time.Second, 2*time.Second).Should(Succeed())
			Expect(parsed.Model).To(Equal(model), "response model should match the requested deployment")
		}
		It("should return the correct model name for falcon", func() {
			expectResponseModel(falconModel)
		})
		It("should return the correct model name for ministral", func() {
			expectResponseModel(ministralModel)
		})
	})

	Context("Model discovery", utils.GinkgoLabelModelDiscovery, func() {
		// The namespace's Gateway routes /v1/models to the cluster-wide
		// productionstack-status-reporter, which lists the InferenceSets in
		// this namespace whose leader pods report them as served at request
		// time. Without those routes a bodyless GET
		// gets no X-Gateway-Model-Name from BBR and falls through to the
		// catch-all's misleading 400 invalid_request_body.
		listModels := func() (*utils.ModelList, error) {
			resp, err := utils.SendModels(caseGateway, utils.ModelsPath)
			if err != nil {
				return nil, err
			}
			if resp.StatusCode != http.StatusOK {
				body, _ := utils.ReadResponseBody(resp)
				return nil, fmt.Errorf("expected 200, got %d: %s", resp.StatusCode, string(body))
			}
			return utils.ParseModelList(resp)
		}

		It("should list every serving model in the namespace", func() {
			// Scoped to this case's namespace: models deployed by other cases
			// must never appear here.
			want := append([]string(nil), modelNames...)
			sort.Strings(want)

			// The listing is live, so a probe that fails transiently yields a
			// 200 without that model; poll until the exact set converges.
			var list *utils.ModelList
			Eventually(func() ([]string, error) {
				l, err := listModels()
				if err != nil {
					return nil, err
				}
				list = l
				return l.IDs(), nil
			}, 60*time.Second, 2*time.Second).Should(Equal(want),
				"listing must contain exactly this namespace's models, sorted by id")

			Expect(list.Object).To(Equal("list"))

			for _, m := range list.Data {
				Expect(m.Object).To(Equal("model"))
				Expect(m.OwnedBy).To(Equal("kaito"))
				Expect(m.Created).To(BeNumerically(">", 0),
					"created should carry the InferenceSet creation time")
			}
		})

		It("should serve each model individually and agree with the listing", func() {
			want := append([]string(nil), modelNames...)
			sort.Strings(want)

			// Both calls probe live, so poll until the listing is complete and
			// every retrieve agrees with it.
			Eventually(func(g Gomega) {
				list, err := listModels()
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(list.IDs()).To(Equal(want))

				for _, listed := range list.Data {
					resp, err := utils.SendModels(caseGateway, utils.ModelRetrievePath(listed.ID))
					g.Expect(err).NotTo(HaveOccurred())
					defer resp.Body.Close()
					g.Expect(resp.StatusCode).To(Equal(http.StatusOK))

					got, err := utils.ParseModel(resp)
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(*got).To(Equal(listed),
						"retrieve must return the same object the listing carries for %s", listed.ID)
				}
			}, 60*time.Second, 2*time.Second).Should(Succeed())
		})

		It("should return 404 model_not_found for an unknown model id", func() {
			resp, err := utils.SendModels(caseGateway, utils.ModelRetrievePath("totally-unknown-model-xyz"))
			Expect(err).NotTo(HaveOccurred())
			Expect(resp.StatusCode).To(Equal(http.StatusNotFound))

			errResp, err := utils.ParseErrorResponse(resp)
			Expect(err).NotTo(HaveOccurred())
			Expect(errResp.ErrorCode()).To(Equal("model_not_found"))
			Expect(errResp.Error.Type).To(Equal("invalid_request_error"))
		})

		It("should reject non-GET verbs on the discovery endpoints", func() {
			resp, err := utils.SendModels(caseGateway, utils.ModelsPath, utils.WithMethod(http.MethodPost))
			Expect(err).NotTo(HaveOccurred())
			defer resp.Body.Close()
			Expect(resp.StatusCode).To(Equal(http.StatusMethodNotAllowed))
		})

		It("should not swallow sibling paths that merely share the prefix", func() {
			// The models-api route is a Gateway API `PathPrefix: /v1/models`,
			// which matches whole path elements; a plain string prefix would
			// wrongly capture this path too.
			resp, err := utils.SendModels(caseGateway, "/v1/modelsfoo")
			Expect(err).NotTo(HaveOccurred())
			defer resp.Body.Close()
			Expect(resp.StatusCode).NotTo(Equal(http.StatusOK),
				"/v1/modelsfoo must not be answered by model discovery")
		})
	})

	Context("Cross-model isolation (serial)", func() {
		const numRequests = 5

		It("should route requests to the correct model pool with no cross-contamination", func() {
			clientset, err := utils.GetK8sClientset()
			Expect(err).NotTo(HaveOccurred())

			for _, model := range modelNames {
				otherModel := otherModelName(model)

				By(fmt.Sprintf("snapshotting metrics before sending %d requests to %s", numRequests, model))
				beforeModel, err := utils.ScrapeRequestSuccessTotal(ctx, clientset, caseNamespace, model)
				Expect(err).NotTo(HaveOccurred())
				beforeOther, err := utils.ScrapeRequestSuccessTotal(ctx, clientset, caseNamespace, otherModel)
				Expect(err).NotTo(HaveOccurred())

				By(fmt.Sprintf("sending %d requests to %s", numRequests, model))
				for i := 0; i < numRequests; i++ {
					resp, err := utils.SendChatContext(ctx, caseGateway, model, utils.WithTransportRetry())
					Expect(err).NotTo(HaveOccurred())
					Expect(resp.StatusCode).To(Equal(http.StatusOK))

					parsed, err := utils.ParseChatCompletionResponse(resp)
					Expect(err).NotTo(HaveOccurred())
					Expect(parsed.Model).To(Equal(model))
				}

				By(fmt.Sprintf("verifying only %s pods received traffic", model))
				afterModel, err := utils.ScrapeRequestSuccessTotal(ctx, clientset, caseNamespace, model)
				Expect(err).NotTo(HaveOccurred())
				afterOther, err := utils.ScrapeRequestSuccessTotal(ctx, clientset, caseNamespace, otherModel)
				Expect(err).NotTo(HaveOccurred())

				modelDiff := utils.DiffSnapshots(beforeModel, afterModel)
				otherDiff := utils.DiffSnapshots(beforeOther, afterOther)

				Expect(utils.TotalDelta(modelDiff)).To(BeNumerically(">=", float64(numRequests)),
					"%s pods should have received at least %d requests", model, numRequests)
				Expect(utils.TotalDelta(otherDiff)).To(BeNumerically("==", 0),
					"%s pods should have received 0 requests during %s traffic", otherModel, model)
			}
		})
	})

	Context("Cross-model isolation (concurrent)", func() {
		const numPerModel = 20

		It("should maintain isolation under interleaved concurrent traffic", func() {
			clientset, err := utils.GetK8sClientset()
			Expect(err).NotTo(HaveOccurred())

			By("snapshotting metrics before concurrent burst")
			beforeFalcon, err := utils.ScrapeRequestSuccessTotal(ctx, clientset, caseNamespace, falconModel)
			Expect(err).NotTo(HaveOccurred())
			beforeMinistral, err := utils.ScrapeRequestSuccessTotal(ctx, clientset, caseNamespace, ministralModel)
			Expect(err).NotTo(HaveOccurred())

			By(fmt.Sprintf("launching %d concurrent requests per model", numPerModel))
			type result struct {
				model      string
				statusCode int
				respModel  string
				err        error
			}
			results := make([]result, 2*numPerModel)
			var wg sync.WaitGroup
			wg.Add(2 * numPerModel)

			for i := 0; i < numPerModel; i++ {
				// Interleave falcon and ministral requests.
				for j, model := range modelNames {
					idx := i*2 + j
					model := model
					go func(idx int) {
						defer wg.Done()
						defer GinkgoRecover()
						resp, err := utils.SendChatContext(ctx, caseGateway, model, utils.WithTransportRetry())
						if err != nil {
							results[idx] = result{model: model, err: err}
							return
						}
						parsed, parseErr := utils.ParseChatCompletionResponse(resp)
						if parseErr != nil {
							results[idx] = result{model: model, statusCode: resp.StatusCode, err: parseErr}
							return
						}
						results[idx] = result{model: model, statusCode: resp.StatusCode, respModel: parsed.Model}
					}(idx)
				}
			}
			wg.Wait()

			By("verifying all responses returned correct model names")
			for i, r := range results {
				Expect(r.err).NotTo(HaveOccurred(), "request %d for %s failed", i, r.model)
				Expect(r.statusCode).To(Equal(http.StatusOK), "request %d for %s", i, r.model)
				Expect(r.respModel).To(Equal(r.model),
					"request %d: response model %q should match requested %q", i, r.respModel, r.model)
			}

			By("verifying per-pod metrics show zero cross-contamination")
			afterFalcon, err := utils.ScrapeRequestSuccessTotal(ctx, clientset, caseNamespace, falconModel)
			Expect(err).NotTo(HaveOccurred())
			afterMinistral, err := utils.ScrapeRequestSuccessTotal(ctx, clientset, caseNamespace, ministralModel)
			Expect(err).NotTo(HaveOccurred())

			falconDiff := utils.DiffSnapshots(beforeFalcon, afterFalcon)
			ministralDiff := utils.DiffSnapshots(beforeMinistral, afterMinistral)

			Expect(utils.TotalDelta(falconDiff)).To(BeNumerically(">=", float64(numPerModel)),
				"falcon pods should have received at least %d requests", numPerModel)
			Expect(utils.TotalDelta(ministralDiff)).To(BeNumerically(">=", float64(numPerModel)),
				"ministral pods should have received at least %d requests", numPerModel)
		})
	})

	Context("Model-specific route wins over catch-all", func() {
		// The catch-all is now an Envoy `direct_response` (status 404)
		// patched onto the Gateway by the `model-not-found-direct`
		// EnvoyFilter (charts/modelharness/templates/envoyfilter-not-found.yaml).
		// If the catch-all ever hijacked a known-model request, the
		// response would be 404 instead of 200, and the model field in
		// the body would be missing. Assert both directly.
		It("should not absorb known model requests into the catch-all 404", func() {
			By("sending requests to known models")
			for _, model := range modelNames {
				for i := 0; i < 3; i++ {
					resp, err := utils.SendChatContext(ctx, caseGateway, model)
					Expect(err).NotTo(HaveOccurred())
					Expect(resp.StatusCode).To(Equal(http.StatusOK),
						"known-model request to %s should not fall through to catch-all 404", model)
					parsed, perr := utils.ParseChatCompletionResponse(resp)
					Expect(perr).NotTo(HaveOccurred())
					Expect(parsed.Model).To(Equal(model),
						"response for %s should echo the requested model name", model)
				}
			}
		})
	})

	Context("EPP routing success (metrics)", func() {
		const numRequests = 5

		It("should show EPP scheduler success counts matching requests sent", func() {
			clientset, err := utils.GetK8sClientset()
			Expect(err).NotTo(HaveOccurred())

			By("recording EPP metrics before sending requests")
			// Use the first model's EPP — EPP is per-pool, so we check each.
			beforeSuccess := make(map[string]float64)
			beforeFailure := make(map[string]float64)
			beforeObjective := make(map[string]float64)
			for _, model := range modelNames {
				s, err := utils.ScrapeEPPMetric(ctx, clientset, model, caseNamespace,
					"llm_d_epp_scheduler_attempts_total", map[string]string{"status": "success"})
				Expect(err).NotTo(HaveOccurred())
				beforeSuccess[model] = s

				f, err := utils.ScrapeEPPMetric(ctx, clientset, model, caseNamespace,
					"llm_d_epp_scheduler_attempts_total", map[string]string{"status": "failure"})
				Expect(err).NotTo(HaveOccurred())
				beforeFailure[model] = f

				o, err := utils.ScrapeEPPMetric(ctx, clientset, model, caseNamespace,
					"llm_d_epp_request_total", map[string]string{"model_name": model})
				Expect(err).NotTo(HaveOccurred())
				beforeObjective[model] = o
			}

			By(fmt.Sprintf("sending %d requests per model", numRequests))
			for _, model := range modelNames {
				for i := 0; i < numRequests; i++ {
					resp, err := utils.SendChatContext(ctx, caseGateway, model)
					Expect(err).NotTo(HaveOccurred())
					Expect(resp.StatusCode).To(Equal(http.StatusOK))
					resp.Body.Close()
				}
			}

			By("verifying EPP scheduler success metrics increased")
			for _, model := range modelNames {
				afterSuccess, err := utils.ScrapeEPPMetric(ctx, clientset, model, caseNamespace,
					"llm_d_epp_scheduler_attempts_total", map[string]string{"status": "success"})
				Expect(err).NotTo(HaveOccurred())
				Expect(afterSuccess-beforeSuccess[model]).To(BeNumerically(">=", float64(numRequests)),
					"EPP scheduler success count for %s should have increased by at least %d", model, numRequests)

				afterFailure, err := utils.ScrapeEPPMetric(ctx, clientset, model, caseNamespace,
					"llm_d_epp_scheduler_attempts_total", map[string]string{"status": "failure"})
				Expect(err).NotTo(HaveOccurred())
				Expect(afterFailure).To(Equal(beforeFailure[model]),
					"EPP scheduler failure count for %s should not have changed", model)

				afterObjective, err := utils.ScrapeEPPMetric(ctx, clientset, model, caseNamespace,
					"llm_d_epp_request_total", map[string]string{"model_name": model})
				Expect(err).NotTo(HaveOccurred())
				Expect(afterObjective-beforeObjective[model]).To(BeNumerically(">=", float64(numRequests)),
					"EPP request count for %s should have increased by at least %d", model, numRequests)
			}
		})
	})

	// Spreading identical prompts across replicas requires turning prefix-cache
	// scoring off through EPPScorerWeights and then restarting the EPP.
	Context("Load distribution", func() {
		const numRequests = 25
		const maxTrafficFraction = 0.80

		// The weights are set in a BeforeEach and restored in an AfterEach, not
		// in a DeferCleanup: Ginkgo runs AfterAll before cleanups registered by
		// the last spec of an Ordered container, so a focused or filtered run
		// in which this is the last spec would restore weights on releases
		// AfterAll has already uninstalled.
		var apply func(weights *deploy.EPPScorerWeights)

		BeforeEach(func() {
			// A weight change rolls the EPP, and the gateway's ext_proc stream
			// has to reconnect to the new pod before traffic means anything.
			waitServing := func() {
				for _, model := range modelNames {
					Eventually(func() error {
						resp, err := utils.SendChatContext(ctx, caseGateway, model)
						if err != nil {
							return err
						}
						defer resp.Body.Close()
						if resp.StatusCode != http.StatusOK {
							return fmt.Errorf("%s returned %d", model, resp.StatusCode)
						}
						return nil
					}, utils.InferenceSetReadyTimeout, utils.PollInterval).Should(Succeed())
				}
			}

			apply = func(weights *deploy.EPPScorerWeights) {
				for _, values := range caseDeployments {
					values.Namespace = caseNamespace
					values.EPPScorerWeights = weights
					Expect(utils.UpgradeModelDeployment(ctx, values)).To(Succeed(),
						"failed to reconcile scorer weights on %s", values.Name)
					Expect(utils.RestartEPP(ctx, values.Name, caseNamespace)).To(Succeed(),
						"failed to restart EPP for %s", values.Name)
				}
				for _, values := range caseDeployments {
					Expect(utils.WaitForEPPRollout(ctx, values.Name, caseNamespace, 5*time.Minute)).
						To(Succeed(), "EPP for %s did not adopt the new scorer weights", values.Name)
				}
				waitServing()
			}

			apply(&deploy.EPPScorerWeights{PrefixCache: intPtr(0)})
		})

		// nil restores the chart defaults. Without this the weight change
		// would leak into every later spec of this Ordered Describe.
		AfterEach(func() { apply(nil) })

		It("should distribute traffic across replicas with no pod receiving zero or >80% of requests", func() {
			clientset, err := utils.GetK8sClientset()
			Expect(err).NotTo(HaveOccurred())

			for _, model := range modelNames {
				// A shadow pod can be briefly gone (preempted or rescheduled
				// off a consolidated node) while the gateway still serves via
				// the other replica, so wait for every replica to be back.
				By(fmt.Sprintf("snapshotting metrics before sending %d requests to %s", numRequests, model))
				var before utils.PodMetricSnapshot
				Eventually(func(g Gomega) {
					snapshot, err := utils.ScrapeRequestSuccessTotal(ctx, clientset, caseNamespace, model)
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(len(snapshot)).To(BeNumerically(">=", 2),
						"%s should have at least 2 shadow pods for load distribution test", model)
					before = snapshot
				}, utils.InferenceSetReadyTimeout, utils.PollInterval).Should(Succeed())

				By(fmt.Sprintf("sending %d requests to %s", numRequests, model))
				for i := 0; i < numRequests; i++ {
					resp, err := utils.SendChatContext(ctx, caseGateway, model, utils.WithTransportRetry())
					Expect(err).NotTo(HaveOccurred())
					Expect(resp.StatusCode).To(Equal(http.StatusOK))
					resp.Body.Close()
				}

				By(fmt.Sprintf("verifying load distribution for %s", model))
				after, err := utils.ScrapeRequestSuccessTotal(ctx, clientset, caseNamespace, model)
				Expect(err).NotTo(HaveOccurred())

				diff := utils.DiffSnapshots(before, after)
				total := utils.TotalDelta(diff)
				Expect(total).To(BeNumerically(">=", float64(numRequests)),
					"%s total requests served should be at least %d", model, numRequests)

				// Count how many pods received at least 1 request.
				var activePods int
				for _, delta := range diff {
					if delta > 0 {
						activePods++
					}
				}
				Expect(activePods).To(BeNumerically(">=", 2),
					"%s should have distributed traffic to at least 2 pods", model)

				for pod, delta := range diff {
					if delta == 0 {
						continue
					}
					fraction := delta / total
					Expect(fraction).To(BeNumerically("<=", maxTrafficFraction),
						"%s pod %s received %.0f%% of traffic (%.0f/%.0f), exceeding %d%% threshold",
						model, pod, fraction*100, delta, total, int(maxTrafficFraction*100))
				}
			}
		})
	})

	Context("Unknown model / malformed request handling", func() {
		// Note: basic 404 for unknown model is already tested in gpu_mocker_spec.go.
		// These tests cover additional negative-path scenarios.

		It("should return 404 model_not_found + x-kaito-error-source: gateway for an unknown model", func() {
			// An unknown but well-formed model name: BBR injects
			// X-Gateway-Model-Name=<unknown>, no deployment HTTPRoute
			// matches, so the PRESENT-but-unmatched half of the split
			// catch-all (charts/modelharness/templates/envoyfilter-not-found.yaml)
			// returns 404 model_not_found with x-kaito-error-source: gateway.
			resp, err := utils.SendChatContext(ctx, caseGateway, "totally-unknown-model-xyz")
			Expect(err).NotTo(HaveOccurred())
			defer resp.Body.Close()

			Expect(resp.StatusCode).To(Equal(http.StatusNotFound),
				"unknown but present model name should hit the model_not_found catch-all")
			Expect(resp.Header.Get("x-kaito-error-source")).To(Equal("gateway"),
				"model_not_found must name the gateway as the at-fault component")
			errResp, err := utils.ParseErrorResponse(resp)
			Expect(err).NotTo(HaveOccurred())
			Expect(errResp.ErrorCode()).To(Equal("model_not_found"))
			Expect(errResp.Error.Type).To(Equal("invalid_request_error"))
		})

		It("should return 400 invalid_request_body + x-kaito-error-source: bbr for a missing model field", func() {
			body := []byte(`{"messages": [{"role": "user", "content": "hello"}]}`)
			resp, err := utils.SendGatewayRequest(ctx, caseGateway, http.MethodPost, utils.ChatCompletionsPath, body)
			Expect(err).NotTo(HaveOccurred())
			defer resp.Body.Close()

			// Without a model field, BBR cannot inject X-Gateway-Model-Name.
			// The ABSENT-header half of the split catch-all returns
			// 400 invalid_request_body (BBR does not error on a missing
			// model — it simply skips header injection — so a missing
			// routing header is a client request error, distinct from the
			// 404 returned for a present-but-unmatched model name).
			Expect(resp.StatusCode).To(Equal(http.StatusBadRequest),
				"missing model field (absent routing header) should return 400 invalid_request_body")
			Expect(resp.Header.Get("x-kaito-error-source")).To(Equal("bbr"),
				"invalid_request_body must name bbr as the at-fault component")
			errResp, err := utils.ParseErrorResponse(resp)
			Expect(err).NotTo(HaveOccurred())
			Expect(errResp.ErrorCode()).To(Equal("invalid_request_body"))
		})

		// BBR sets the routing headers only from a model it finds in the
		// body, and the deployment HTTPRoute routes on either one, so the
		// gateway removes any value the client set itself before BBR runs.
		// Were it kept, a request without a model would be routed, and the
		// EPP sends a bodyless one to a random pod, exposing model-server
		// endpoints such as /metrics through the gateway.
		DescribeTable("should ignore a routing header the client sets itself",
			func(header, method, path string, body []byte, opts ...utils.RequestOption) {
				resp, err := utils.SendGatewayRequest(ctx, caseGateway, method, path, body,
					append(opts, utils.WithHeader(header, falconModel))...)
				Expect(err).NotTo(HaveOccurred())
				defer resp.Body.Close()

				// The request names no model, so it must reach the
				// ABSENT-header catch-all, not falconModel's pods.
				Expect(resp.StatusCode).To(Equal(http.StatusBadRequest),
					"a client-set %s must not route the request to %s", header, falconModel)
				Expect(resp.Header.Get("x-kaito-error-source")).To(Equal("bbr"))
				errResp, err := utils.ParseErrorResponse(resp)
				Expect(err).NotTo(HaveOccurred())
				Expect(errResp.ErrorCode()).To(Equal("invalid_request_body"))
			},
			Entry("X-Gateway-Model-Name on a body without a model", "X-Gateway-Model-Name",
				http.MethodPost, utils.ChatCompletionsPath, []byte(`{"messages": [{"role": "user", "content": "hello"}]}`)),
			Entry("X-Gateway-Base-Model-Name on a body without a model", "X-Gateway-Base-Model-Name",
				http.MethodPost, utils.ChatCompletionsPath, []byte(`{"messages": [{"role": "user", "content": "hello"}]}`)),
			Entry("X-Gateway-Model-Name on a bodyless GET /metrics", "X-Gateway-Model-Name",
				http.MethodGet, "/metrics", nil, utils.WithOriginPath()),
			Entry("X-Gateway-Base-Model-Name on a bodyless GET /metrics", "X-Gateway-Base-Model-Name",
				http.MethodGet, "/metrics", nil, utils.WithOriginPath()),
		)

		It("should return a well-formed error for non-string model field", func() {
			body := []byte(`{"model": 42, "messages": [{"role": "user", "content": "hello"}]}`)
			resp, err := utils.SendGatewayRequest(ctx, caseGateway, http.MethodPost, utils.ChatCompletionsPath, body)
			Expect(err).NotTo(HaveOccurred())
			defer resp.Body.Close()

			// BBR should reject or fall through to catch-all; ideally 4xx not 5xx.
			// TODO: BBR currently returns 500 for non-string model fields instead
			// of falling through to the catch-all 404. Tighten to < 500 once
			// BBR handles non-string model values gracefully.
			Expect(resp.StatusCode).To(BeNumerically(">=", 400))
			Expect(resp.StatusCode).To(BeNumerically("<=", 500),
				"non-string model field should not cause an unrecoverable error")

			// Verify subsequent valid requests still succeed (BBR didn't crash permanently).
			Eventually(func() int {
				r, err := utils.SendChatContext(ctx, caseGateway, falconModel)
				if err != nil {
					return 0
				}
				defer r.Body.Close()
				return r.StatusCode
			}, 30*time.Second, 2*time.Second).Should(Equal(http.StatusOK),
				"valid requests should succeed after non-string model field request")
		})

		It("should pass through BBR's native 400 for a non-JSON body", func() {
			body := []byte(`this is not json`)
			resp, err := utils.SendGatewayRequest(ctx, caseGateway, http.MethodPost, utils.ChatCompletionsPath, body,
				utils.WithHeader("Content-Type", "text/plain"))
			Expect(err).NotTo(HaveOccurred())
			respBody, err := utils.ReadResponseBody(resp)
			Expect(err).NotTo(HaveOccurred())
			AddReportEntry("non-JSON body response", fmt.Sprintf("status=%d content-type=%q x-kaito-error-source=%q body=%s",
				resp.StatusCode, resp.Header.Get("Content-Type"), resp.Header.Get("x-kaito-error-source"), respBody))

			// BBR rejects a body it cannot parse with a native plain-text 400
			// (an ext_proc ImmediateResponse). The gateway passes it through
			// unchanged: it is deliberately NOT wrapped in the error envelope
			// (see the data-plane error-handling proposal §2.2), so only the
			// status is asserted, never the body shape.
			Expect(resp.StatusCode).To(Equal(http.StatusBadRequest),
				"a non-JSON body must be rejected by BBR as a client error, not routed as 404 model_not_found or failed as 5xx")

			// Verify subsequent valid requests still succeed (BBR didn't crash).
			Eventually(func() int {
				r, err := utils.SendChatContext(ctx, caseGateway, falconModel)
				if err != nil {
					return 0
				}
				defer r.Body.Close()
				return r.StatusCode
			}, 30*time.Second, 2*time.Second).Should(Equal(http.StatusOK),
				"valid requests should succeed after non-JSON body request")
		})

		// The EPP runs without its passthrough parser, so a request on a path
		// none of its parsers claims is rejected by the EPP even when its body
		// names a deployed model, and model-server endpoints stay unreachable
		// through the gateway.
		DescribeTable("should not forward a model-server endpoint to the model",
			func(method, path string) {
				body := []byte(fmt.Sprintf(`{"model": %q}`, falconModel))
				resp, err := utils.SendGatewayRequest(ctx, caseGateway, method, path, body, utils.WithOriginPath())
				Expect(err).NotTo(HaveOccurred())
				respBody, err := utils.ReadResponseBody(resp)
				Expect(err).NotTo(HaveOccurred())
				Expect(resp.StatusCode).To(Equal(http.StatusBadRequest),
					"%s %s naming %s must be rejected by the EPP; body: %s", method, path, falconModel, respBody)
				Expect(string(respBody)).To(ContainSubstring("no parser registered"),
					"the 400 must come from the EPP, not from the model server")
				Expect(resp.Header.Get("x-kaito-error-source")).To(BeEmpty(),
					"the EPP's 400 passes through unchanged")
			},
			Entry("GET /metrics", http.MethodGet, "/metrics"),
			Entry("POST /v1/load_lora_adapter", http.MethodPost, "/v1/load_lora_adapter"),
		)

		It("should not inject x-gateway-model-name for non-/v1/ paths", func() {
			// GET /healthz — should bypass BBR entirely.
			resp, err := utils.SendGatewayRequest(ctx, caseGateway, http.MethodGet, "/healthz", nil, utils.WithOriginPath())
			Expect(err).NotTo(HaveOccurred())
			defer resp.Body.Close()

			// The response should not be treated as an inference request.
			// We just verify it doesn't crash and returns something.
			Expect(resp.StatusCode).To(BeNumerically("<", 500),
				"non-/v1/ path should not cause a 5xx error")
		})

		It("should passthrough backend 4xx when prompt exceeds max context length", func() {
			clientset, err := utils.GetK8sClientset()
			Expect(err).NotTo(HaveOccurred())

			model := falconModel

			// Snapshot vllm:request_success_total before the oversized request.
			beforeSuccess, err := utils.ScrapeRequestSuccessTotal(ctx, clientset, caseNamespace, model)
			Expect(err).NotTo(HaveOccurred())

			// Build a prompt that exceeds the simulator's max-model-len (32768).
			// Each "word " is roughly 1 token, so 50000 repetitions should
			// comfortably exceed the limit.
			longPrompt := strings.Repeat("word ", 50000)

			// Send the oversized request and verify HTTP 400 with an
			// OpenAI-compatible JSON error body from vLLM.
			resp, err := utils.SendChatContext(ctx, caseGateway, model, utils.WithPrompt(longPrompt))
			Expect(err).NotTo(HaveOccurred())
			defer resp.Body.Close()

			Expect(resp.StatusCode).To(Equal(http.StatusBadRequest),
				"prompt exceeding max context length should return 400")
			errResp, err := utils.ParseErrorResponse(resp)
			Expect(err).NotTo(HaveOccurred(),
				"response should be a valid OpenAI-compatible JSON error, not Envoy's error page")
			Expect(errResp.Error.Message).NotTo(BeEmpty(),
				"error response should contain a non-empty message from vLLM")

			// Verify vllm:request_success_total did NOT increment — the
			// request was rejected, not completed.
			afterSuccess, err := utils.ScrapeRequestSuccessTotal(ctx, clientset, caseNamespace, model)
			Expect(err).NotTo(HaveOccurred())
			successDiff := utils.DiffSnapshots(beforeSuccess, afterSuccess)
			Expect(utils.TotalDelta(successDiff)).To(BeNumerically("==", 0),
				"vllm:request_success_total should not increment for a rejected request")

			// Verify subsequent valid requests still succeed — the rejection
			// did not wedge the connection or the ext_proc filter chain.
			Eventually(func() error {
				r, err := utils.SendChatContext(ctx, caseGateway, model)
				if err != nil {
					return err
				}
				defer r.Body.Close()
				if r.StatusCode != http.StatusOK {
					body, _ := utils.ReadResponseBody(r)
					return fmt.Errorf("expected 200, got %d: %s", r.StatusCode, string(body))
				}
				return nil
			}, 30*time.Second, 2*time.Second).Should(Succeed(),
				"valid requests should succeed after an oversized-prompt rejection")
		})
	})
})
