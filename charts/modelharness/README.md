# modelharness

Per-namespace shared resources for production-stack workloads. One `modelharness` release per workload namespace provisions everything every model deployment in that namespace shares:

- the Istio `Gateway` that fronts the namespace,
- the catch-all `EnvoyFilter` (`model-not-found-direct`) that returns an OpenAI-compatible `404 model_not_found` directly from Envoy for any path not matched by a deployment-specific `HTTPRoute`,
- the `models-api` `HTTPRoute` that forwards `GET /v1/models` and `GET /v1/models/{id}` to the cluster-wide model discovery endpoint (`productionstack-status-reporter`), plus the `ReferenceGrant` that authorises it to reach the reporter's namespace. On an App Routing cluster this route also publishes the namespace hostname to DNS before any model is deployed,
- the per-namespace `EnvoyFilter` that injects BBR's ext_proc into the Gateway HCM, preceded by a Lua filter that removes any client-supplied `X-Gateway-Model-Name` / `X-Gateway-Base-Model-Name` so only BBR sets them,
- (when `cors.enabled`) the first-position `gateway-cors` Lua filter that answers allowed browser preflights locally and decorates authenticated `/v1` responses,
- the unified-error `local_reply` filter that maps fail-closed BBR / ext_authz outages and any other `>= 500` reply onto a consistent OpenAI-compatible error envelope,
- (when `auth.enabled`) the `AuthorizationPolicy` and `APIKey` CR that wire the Gateway into the cluster-wide `apikey-ext-authz` CUSTOM provider,
- (when `networkPolicy.enabled`) a `CiliumNetworkPolicy` that locks down East-West ingress to inference workloads in the namespace.

A namespace may host one or more `modeldeployment` releases, all of which share its Gateway.

## Rendered resources

| Resource (Kind)                                | Group / Version                  | Toggle                       | Purpose                                                                                                                                                                                |
| ---------------------------------------------- | -------------------------------- | ---------------------------- | -------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `Gateway`                                      | `gateway.networking.k8s.io/v1`   | always                       | Public entry point for the namespace; `gatewayClassName: istio`, HTTP/80 by default.                                                                                                   |
| `EnvoyFilter` `bbr-ext-proc`                   | `networking.istio.io/v1alpha3`   | always                       | Injects the cluster-wide BBR ext_proc into the Gateway HCM, scoped via `workloadSelector`, directly after the ext_authz filters (first, behind CORS, without auth). That keeps it ahead of the InferencePool / EPP ext_proc without anchoring on that filter, which Istio only adds once an InferencePool is attached. Directly before BBR it inserts `kaito.strip-routing-headers`, a Lua filter that removes any client-supplied `X-Gateway-Model-Name` / `X-Gateway-Base-Model-Name` and re-resolves the route, so a client cannot route a request without a `model` by setting them. BBR itself ships in `productionstack` / `body-based-routing`. |
| `EnvoyFilter` `gateway-cors`                   | `networking.istio.io/v1alpha3`   | `cors.enabled`               | Inserts `kaito.cors` first in the Gateway HCM. It validates and locally answers allowed `/v1` preflights before auth, rejects disallowed Origin-bearing `/v1` requests, and adds CORS headers to actual responses without bypassing authentication. |
| `EnvoyFilter` `model-not-found-direct`         | `networking.istio.io/v1alpha3`   | always                       | Patches `direct_response` routes onto the Gateway HCM; returns an OpenAI 404 for any unknown-model path. Required to keep API-key ext_authz running on unknown-model requests. |
| `HTTPRoute` `models-api`                       | `gateway.networking.k8s.io/v1`   | always                       | Routes `GET /v1/models` and `GET /v1/models/{id}` to the cluster-wide `productionstack-status-reporter`, setting `X-Kaito-Gateway-Namespace`. Istio places it ahead of the catch-all routes. With `cloudprovider=azure` it carries the default-domain hostname, so App Routing publishes the namespace hostname to DNS even before any `modeldeployment` exists. |
| `ReferenceGrant` `modelharness-<namespace>-models-api` | `gateway.networking.k8s.io/v1beta1` | `modelsAPI.serviceNamespace` differs from the workload namespace | Rendered into `modelsAPI.serviceNamespace`; lets the `models-api` route reference the `productionstack-status-reporter` Service across namespaces. |
| `EnvoyFilter` `gateway-filter-outage-local-reply` | `networking.istio.io/v1alpha3` | always                       | Single namespace-scoped `local_reply` that maps fail-closed BBR / ext_authz / EPP outages, an EPP that cannot place a request (`model_unavailable`), gateway data-plane health failures, and any remaining 5xx onto the unified error envelope. An EPP that cannot place a request answers `503` (endpoint picker protocol); any other EPP `5xx` is an EPP failure (Envoy's ext_proc `status_on_error`, default `500`). The mappers use only core `local_reply` filters. |
| `EnvoyFilter` `apikey-ext-authz`               | `networking.istio.io/v1alpha3`   | `auth.enabled`               | Splices `envoy.filters.http.ext_authz` into the Gateway pod and points it at the cluster-wide `apikey-authz` gRPC Service installed by `productionstack/llm-gateway-apikey`.           |
| `AuthorizationPolicy` `apikey-gateway-ext-authz` | `security.istio.io/v1`         | `auth.enabled`               | Per-namespace CUSTOM policy that gates traffic through the cluster-wide `apikey-ext-authz` extension provider on the Gateway pod.                                                       |
| `APIKey` `default`                             | `apikeys.kaito.sh/v1alpha1`      | `auth.enabled`               | Triggers the `apikey-operator` to reconcile a Secret (`llm-api-key`) holding the bearer token clients send.                                                                            |
| `CiliumNetworkPolicy` `inference-pods-ingress` | `cilium.io/v2`                   | `networkPolicy.enabled`      | Selects pods labelled `kaito.sh/owned-by: modeldeployment` and admits ingress from the same namespace plus `networkPolicy.allowedIngressNamespaces`; all other ingress is dropped.     |
| `Namespace`                                    | `v1`                             | `manageNamespace` (default `true`) | Stamped with `productionstack.kaito.sh/managed-by: modelharness` so the status reporter can discover it. Skipped when the release namespace is the workload namespace.            |

## Cilium requirement for the network-policy path

The chart renders `cilium.io/v2` `CiliumNetworkPolicy` (CNP) rather than `networking.k8s.io/v1` `NetworkPolicy`, because on the AKS Azure-CNI overlay dataplane a vanilla K8s `NetworkPolicy` that selects a pod created **before** the policy is installed is intermittently never compiled into the per-endpoint BPF map (the `CiliumEndpoint` reports `status.policy.ingress.enforcing=false` and traffic flows unrestricted). Native CNPs bypass that translation step and reconcile through Cilium's own path, becoming enforcing within a single tick.

Production deployments should therefore run on a cluster with the Cilium dataplane enabled — for AKS this means `--network-dataplane cilium --network-policy cilium` (see [`hack/e2e/scripts/setup-cluster.sh`](../../hack/e2e/scripts/setup-cluster.sh)). If you cannot run Cilium, set `networkPolicy.enabled=false` and apply equivalent ingress isolation out-of-band.

## Install

OCI (recommended):

```sh
helm install modelharness oci://ghcr.io/kaito-project/helm/modelharness \
  --version <X.Y.Z> \
  --namespace my-models \
  --create-namespace
```

In-tree:

```sh
helm install modelharness ./charts/modelharness \
  --namespace my-models \
  --create-namespace
```

Enable API-key auth, browser access from two exact origins, and customize the allowed ingress namespaces:

```sh
helm install modelharness oci://ghcr.io/kaito-project/helm/modelharness \
  --version <X.Y.Z> \
  --namespace my-models \
  --create-namespace \
  --set auth.enabled=true \
  --set cors.enabled=true \
  --set-string 'cors.allowedOrigins[0]=https://app.example.com' \
  --set-string 'cors.allowedOrigins[1]=http://localhost:3000' \
  --set 'networkPolicy.allowedIngressNamespaces={keda,kaito-system,kube-system,monitoring}'
```

For non-credentialed browser access from every origin, configure the wildcard as
its only origin and explicitly disable credentials:

```sh
helm install modelharness oci://ghcr.io/kaito-project/helm/modelharness \
  --version <X.Y.Z> \
  --namespace my-models \
  --create-namespace \
  --set auth.enabled=true \
  --set cors.enabled=true \
  --set-string 'cors.allowedOrigins[0]=*' \
  --set cors.allowCredentials=false
```

## Inputs

Top-level values (see [`values.yaml`](./values.yaml) for the full schema, defaults, and inline documentation; cross-field constraints that JSON Schema cannot express are enforced by [`values.schema.json`](./values.schema.json) at install time).

| Key                                       | Default                          | Description                                                                                                                                                                                                |
| ----------------------------------------- | -------------------------------- | ---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `namespace`                               | `.Release.Namespace`             | Workload namespace that owns the rendered resources.                                                                                                                                                       |
| `manageNamespace`                         | `true`                           | Render the workload `Namespace` object (stamped with the discovery label). Skipped when the release namespace is the workload namespace.                                                                   |
| `gatewayName`                             | `<namespace>`                    | Per-namespace Istio Gateway name. The Service follows Istio's `<gatewayName>-istio` convention.                                                                                                            |
| `gatewayClassName`                        | `istio`                          | `GatewayClass` the Gateway binds to (AKS Istio add-on with App Routing: `approuting-istio`).                                                                                                               |
| `gatewayPort`                             | `80`                             | HTTP listener port on the Gateway. Non-cloud only; the `cloudprovider=azure` Gateway is HTTPS-only.                                                                                                                                                                         |
| `bbr.name` / `bbr.namespace` / `bbr.port` | `body-based-router` / `kaito-system` / `9004` | Cluster FQDN coordinates of the BBR Service installed by `productionstack/body-based-routing`. Must match wherever BBR was installed.                                                              |
| `bbr.outlierDetection.*`                  | see `values.yaml`                | Passive outlier detection on the BBR ext_proc upstream cluster so an erroring replica is ejected before tripping the fail-closed `502 bbr_unavailable` path.                                               |
| `cors.enabled`                            | `true`                           | Render the first-position `gateway-cors` Lua filter for browser access to `/v1` and descendants.                                                                                                           |
| `cors.allowedOrigins`                     | `["*"]`                          | Canonical exact HTTP(S) origins with lowercase hosts and optional non-default ports in the range 0–65535, or sole wildcard `*`. Multiple exact origins are supported. Configured `null`, partial wildcards, credentials, paths, queries, fragments, trailing slashes, and explicit default ports are rejected. |
| `cors.allowedMethods`                     | `[GET, POST]`                    | Requested and actual methods allowed for Origin-bearing `/v1` requests.                                                                                                                                    |
| `cors.allowedHeaders`                     | `[Authorization, Content-Type, API-Key, X-API-Key]` | Case-insensitive request-header allowlist used to validate preflights.                                                                                                    |
| `cors.exposedHeaders`                     | `[X-Kaito-Error-Source, X-Kaito-Requested-Model]` | Response headers exposed to browser code.                                                                                                                            |
| `cors.allowCredentials` / `.maxAgeSeconds` | `false` / `600`                 | Whether exact-origin responses allow browser credentials and how long a browser may cache a successful preflight. Wildcard requires `false`.                                                                |
| `auth.enabled`                            | `false`                          | Render the per-namespace API-key auth artifacts (`AuthorizationPolicy`, `APIKey`, `apikey-ext-authz` `EnvoyFilter`).                                                                                       |
| `auth.apiKeyName`                         | `default`                        | Name of the rendered `APIKey` CR.                                                                                                                                                                          |
| `auth.extAuthz.*`                         | `apikey-authz` / `llm-gateway-auth` / `9001` / `5s` | Cluster-wide `apikey-authz` gRPC Service coordinates the per-namespace `EnvoyFilter` targets. Defaults match the `llm-gateway-apikey` subchart.                                              |
| `networkPolicy.enabled`                   | `true`                           | Render the per-namespace `CiliumNetworkPolicy`. **Requires the Cilium dataplane** (see above). Disable when running on a non-Cilium cluster.                                                               |
| `networkPolicy.allowedIngressNamespaces`  | `[keda, kaito-system, kube-system, monitoring]` | Cross-namespace ingress allowlist for inference pods. Each entry renders a `fromEndpoints` clause keyed off `k8s:io.kubernetes.pod.namespace`. Empty = strict per-namespace isolation. |
| `modelsAPI.serviceNamespace` / `.servicePort` | `kube-system` / `8082` | Where the cluster-wide `productionstack-status-reporter` models Service actually runs. The Service *name* is pinned, so only these two need to match the umbrella install. |
| `modelsAPI.timeout`                       | `10s`                            | Request timeout of the `models-api` route (HTTPRoute `timeouts.request`, Gateway API duration format). It must exceed the status reporter's probe deadline (`productionstack-status-reporter.modelsAPI.probe.deadlineSeconds` in the productionstack chart, `5` by default), which bounds how long the reporter spends checking that deployments are serving. Otherwise clients get a Gateway timeout instead of a partial listing. |

## Browser CORS

A browser preflights the same URL it will call. With the example configuration above, this request is validated and answered locally by Envoy with `204`; it never reaches JWT validation, `ext_authz`, BBR, EPP, or a model:

```http
OPTIONS /v1/chat/completions
Origin: https://app.example.com
Access-Control-Request-Method: POST
Access-Control-Request-Headers: authorization, content-type
```

The subsequent `POST /v1/chat/completions` still traverses the complete authentication and model-routing chain. CORS does not replace API-key or Entra authentication, and a request without valid credentials still receives `401`.

When CORS is enabled:

- exact mode accepts one or more canonical origins (lowercase host, no explicit default port), reflects only the matched origin, may emit `Access-Control-Allow-Credentials: true`, and includes `Vary: Origin`;
- wildcard mode requires `allowedOrigins: ["*"]` and `allowCredentials: false`. It admits every non-empty browser Origin, including opaque `Origin: null`, emits literal `Access-Control-Allow-Origin: *`, never emits `Access-Control-Allow-Credentials`, and omits `Origin` from `Vary`;
- wildcard preflight responses still vary on `Access-Control-Request-Method` and `Access-Control-Request-Headers`, because those allowlists remain enforced;
- a configured literal `null`, partial wildcard such as `https://*.example.com`, or wildcard mixed with any exact origin is rejected;
- an Origin-bearing `/v1` request with a disallowed origin or method receives local `403`;
- a recognized preflight with a disallowed requested header receives local `403`;
- a bare `OPTIONS` request is not a preflight and remains subject to authentication;
- requests without `Origin` continue normally for authenticated CLI and service clients;
- paths outside `/v1` are unaffected.

## Model discovery

The namespace's Gateway serves the OpenAI model-discovery surface:

```console
$ curl -H "Authorization: Bearer $KEY" http://my-models.gw.example.com/v1/models
{"object":"list","data":[{"id":"chat-phi","object":"model","created":1772000000,"owned_by":"kaito"}]}
```

The listing is scoped to this workload namespace and each `id` is the `modeldeployment` name — the same value `X-Gateway-Model-Name` matches — so a discovered model can be sent straight back in the `model` field.

Two properties are worth calling out:

- **The namespace is not derived from `Host`.** The `models-api` route sets (overwrites) `X-Kaito-Gateway-Namespace`, so a client cannot forge it to enumerate another tenant's models.
- **It is live and best-effort.** A model is listed only when, at request time, one of its Ready leader pods reports it in its own `GET /v1/models`. A deployment that is still starting, scaled to zero, failed, or cannot be checked before the reporter's deadline is left out, and `GET /v1/models/{id}` returns `404 model_not_found` for it. A listed model was serving a moment ago; an omitted one may only be temporarily unreachable.

## Companion charts

- [`charts/productionstack`](../productionstack/README.md) — cluster-level components (BBR data plane, KEDA Kaito scaler, llm-gateway-apikey control plane) that `modelharness` references.
- [`charts/modeldeployment`](../modeldeployment/README.md) — installed per model into a namespace whose Gateway / harness this chart provisioned.
