#!/usr/bin/env bash
# ---------------------------------------------------------------------------
# setup-cluster.sh — Create an AKS cluster for E2E testing.
#
# Prerequisite: the resource group and ACR must already exist (created by
# `prepare-image.sh` or the CI "Prepare gpu-node-mocker image" step). This
# script intentionally only creates the AKS cluster so its wall time can be
# measured in isolation.
#
# Environment variables (all required unless defaults are acceptable):
#   RESOURCE_GROUP        — Azure resource group name  (default: kaito-rg)
#   CLUSTER_NAME          — AKS cluster name           (default: kaito-aks)
#   ACR_NAME              — ACR registry name           (default: <cluster_name>acr, sanitized)
#   LOCATION              — Azure region               (default: australiaeast)
#   AZURE_SUBSCRIPTION_ID — subscription passed to every az call; unset falls
#                           back to the CLI default
#   NODE_COUNT            — Number of worker nodes      (default: 2)
#   NODE_VM_SIZE          — VM SKU for the node pool    (default: Standard_D8d_v4)
#   E2E_PROVIDER          — upstream|azure              (default: azure)
#                           Azure uses managed KEDA and App Routing; upstream
#                           uses Helm KEDA and standalone Istio.
#   AKS_PREVIEW_VERSION   — aks-preview extension version (default: 21.0.0b9)
#   GATEWAY_API_VERSION   — Gateway API CRD version    (sourced from versions.env)
#   KEDA_VERSION          — KEDA Helm chart version    (sourced from versions.env)
#   ISTIO_VERSION         — Istio control-plane version (sourced from versions.env)
#   KEDA_NAMESPACE        — Override the namespace KEDA is installed into
#                           (derived from E2E_PROVIDER when unset)
#   KAITO_NODE_PROVISIONER — Provisioner KAITO is configured to use
#                            (azure-gpu-provisioner | karpenter, default
#                            karpenter). With ENABLE_NODE_MOCKER=false and
#                            karpenter, the cluster is created with OIDC issuer
#                            and Workload Identity so the self-managed Karpenter
#                            Helm install can federate credentials.
#   E2E_MODEL_STREAMING   — true also creates the cluster with the Blob CSI
#                           driver, OIDC issuer and Workload Identity that the
#                           ModelMirror/ModelStreaming setup needs (default: false)
# ---------------------------------------------------------------------------
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

# Node-provisioner selection (decoupled from real-vs-mocked):
#   KAITO_NODE_PROVISIONER — azure-gpu-provisioner | karpenter (default karpenter).
#   ENABLE_NODE_MOCKER     — true (default): deploy gpu-node-mocker; false: real provisioner.
NODE_PROVISIONER="${KAITO_NODE_PROVISIONER:-karpenter}"
ENABLE_NODE_MOCKER="${ENABLE_NODE_MOCKER:-true}"

RESOURCE_GROUP="${RESOURCE_GROUP:-kaito-rg}"
CLUSTER_NAME="${CLUSTER_NAME:-kaito-aks}"
# ACR names must be alphanumeric, 5-50 chars. Strip dashes from cluster name.
ACR_NAME="${ACR_NAME:-$(echo "${CLUSTER_NAME}acr" | tr -d '-' | head -c 50)}"
LOCATION="${LOCATION:-australiaeast}"
NODE_COUNT="${NODE_COUNT:-2}"
NODE_VM_SIZE="${NODE_VM_SIZE:-Standard_D8d_v4}"
E2E_PROVIDER="${E2E_PROVIDER:-azure}"
AKS_PREVIEW_VERSION="${AKS_PREVIEW_VERSION:-21.0.0b9}"

# shellcheck source=lib-provider.sh
source "${SCRIPT_DIR}/lib-provider.sh"

# Passed per call rather than via `az account set`: the CLI profile is global
# state and the E2E runner is shared with concurrent jobs.
AZ_SUB=()
if [[ -n "${AZURE_SUBSCRIPTION_ID:-}" ]]; then
  AZ_SUB=(--subscription "${AZURE_SUBSCRIPTION_ID}")
fi

# Provider profiles declare optional AKS features such as managed KEDA.
EXTRA_AKS_ARGS=()

# Managed Gateway API is enabled on every cluster and requires the aks-preview
# extension plus the subscription-level ManagedGatewayAPIPreview feature.
AZURE_CLI_MIN_VERSION="2.85.0"
AZURE_CLI_VERSION=$(az version --query '"azure-cli"' -o tsv)
if [[ "$(printf '%s\n' "${AZURE_CLI_MIN_VERSION}" "${AZURE_CLI_VERSION}" | sort -V | head -n1)" != "${AZURE_CLI_MIN_VERSION}" ]]; then
  echo "Azure CLI ${AZURE_CLI_MIN_VERSION}+ is required by aks-preview ${AKS_PREVIEW_VERSION}; found ${AZURE_CLI_VERSION}." >&2
  exit 1
fi

echo "=== Installing aks-preview ${AKS_PREVIEW_VERSION} Azure CLI extension ==="
az extension remove --name aks-preview >/dev/null 2>&1 || true
az extension add \
  --name aks-preview \
  --version "${AKS_PREVIEW_VERSION}" \
  --yes

echo "=== Ensuring ManagedGatewayAPIPreview feature flag is registered ==="
FEATURE_STATE=$(az feature show ${AZ_SUB[@]+"${AZ_SUB[@]}"} \
  --namespace Microsoft.ContainerService \
  --name ManagedGatewayAPIPreview \
  --query properties.state -o tsv 2>/dev/null || echo "NotRegistered")
if [[ "${FEATURE_STATE}" != "Registered" ]]; then
  echo "Registering ManagedGatewayAPIPreview (current state: ${FEATURE_STATE})..."
  az feature register ${AZ_SUB[@]+"${AZ_SUB[@]}"} \
    --namespace Microsoft.ContainerService \
    --name ManagedGatewayAPIPreview >/dev/null
  for _ in $(seq 1 60); do
    FEATURE_STATE=$(az feature show ${AZ_SUB[@]+"${AZ_SUB[@]}"} \
      --namespace Microsoft.ContainerService \
      --name ManagedGatewayAPIPreview \
      --query properties.state -o tsv 2>/dev/null || echo "")
    [[ "${FEATURE_STATE}" == "Registered" ]] && break
    sleep 15
  done
  if [[ "${FEATURE_STATE}" != "Registered" ]]; then
    echo "WARNING: ManagedGatewayAPIPreview not Registered after wait (state=${FEATURE_STATE}). Continuing; az aks create will fail if it is required." >&2
  fi
  az provider register ${AZ_SUB[@]+"${AZ_SUB[@]}"} --namespace Microsoft.ContainerService >/dev/null || true
fi

configure_app_routing_cluster() {
  echo "=== Ensuring AKSHTTPCustomFeatures feature flag is registered ==="
  FEATURE_STATE=$(az feature show ${AZ_SUB[@]+"${AZ_SUB[@]}"} \
    --namespace Microsoft.ContainerService \
    --name AKSHTTPCustomFeatures \
    --query properties.state -o tsv 2>/dev/null || echo "NotRegistered")
  if [[ "${FEATURE_STATE}" != "Registered" ]]; then
    echo "Registering AKSHTTPCustomFeatures (current state: ${FEATURE_STATE})..."
    az feature register ${AZ_SUB[@]+"${AZ_SUB[@]}"} \
      --namespace Microsoft.ContainerService \
      --name AKSHTTPCustomFeatures >/dev/null
    for _ in $(seq 1 60); do
      FEATURE_STATE=$(az feature show ${AZ_SUB[@]+"${AZ_SUB[@]}"} \
        --namespace Microsoft.ContainerService \
        --name AKSHTTPCustomFeatures \
        --query properties.state -o tsv 2>/dev/null || echo "")
      [[ "${FEATURE_STATE}" == "Registered" ]] && break
      sleep 15
    done
    if [[ "${FEATURE_STATE}" != "Registered" ]]; then
      echo "AKSHTTPCustomFeatures not Registered after wait (state=${FEATURE_STATE})." >&2
      exit 1
    fi
    az provider register ${AZ_SUB[@]+"${AZ_SUB[@]}"} --namespace Microsoft.ContainerService >/dev/null || true
  fi
  EXTRA_AKS_ARGS+=(
    --enable-keda
    --enable-app-routing-istio
    --enable-default-domain
    --aks-custom-headers EnableGatewayAPIInferenceExtension=true
  )
}
run_provider_hook configure_cluster

# Karpenter needs cluster OIDC issuer + Workload Identity so a self-managed
# Karpenter Helm install can obtain federated credentials to call the Azure ARM
# API. Only for a real Karpenter backend (ENABLE_NODE_MOCKER=false); the mocker
# fabricates fake nodes and needs no federated Azure credentials.
# --node-provisioning-mode Auto is intentionally NOT set — it enables AKS-managed
# NAP, which conflicts with the self-managed Karpenter Helm install.
WORKLOAD_IDENTITY=false
if [[ "${NODE_PROVISIONER}" == "karpenter" && "${ENABLE_NODE_MOCKER}" != "true" ]]; then
  WORKLOAD_IDENTITY=true
fi
# ModelMirror/ModelStreaming mount weights through the Blob CSI driver with a
# federated identity. Enabling them here avoids a later `az aks update`, which
# AKS rejects while the add-on operation it starts after create is running.
if [[ "${E2E_MODEL_STREAMING:-false}" == "true" ]]; then
  EXTRA_AKS_ARGS+=(--enable-blob-driver)
  WORKLOAD_IDENTITY=true
fi
if [[ "${WORKLOAD_IDENTITY}" == "true" ]]; then
  EXTRA_AKS_ARGS+=(--enable-oidc-issuer --enable-workload-identity)
fi

# --enable-aad turns on AKS-managed Microsoft Entra ID integration: an Azure
# Policy assigned to a management group above the E2E subscription
# (CloudGov_KubernAuthN_AAD) denies creating an AKS cluster without it. The
# cluster keeps its local admin account, which the kubeconfig fetched below
# uses.
echo "=== Creating AKS cluster ${CLUSTER_NAME} (provider=${E2E_PROVIDER}, node-provisioner=${NODE_PROVISIONER}) ==="
az aks create ${AZ_SUB[@]+"${AZ_SUB[@]}"} \
  --resource-group "${RESOURCE_GROUP}" \
  --name "${CLUSTER_NAME}" \
  --node-count "${NODE_COUNT}" \
  --node-vm-size "${NODE_VM_SIZE}" \
  --enable-managed-identity \
  --enable-aad \
  --attach-acr "${ACR_NAME}" \
  --network-plugin azure \
  --network-plugin-mode overlay \
  --network-dataplane cilium \
  --network-policy cilium \
  --enable-gateway-api \
  --generate-ssh-keys \
  ${AKS_K8S_VERSION:+--kubernetes-version "${AKS_K8S_VERSION}"} \
  "${EXTRA_AKS_ARGS[@]}"

echo "=== Waiting for AKS provisioningState=Succeeded ==="
# `az aks create` blocks on the ARM operation, but on retried/throttled CLI
# requests it has been observed to return while the resource is still in
# Creating/Updating. Gate explicitly on provisioningState=Succeeded before
# trusting the cluster so install-components.sh never runs against a
# half-provisioned control plane.
PROVISIONING_STATE=""
for i in $(seq 1 60); do
  PROVISIONING_STATE=$(az aks show ${AZ_SUB[@]+"${AZ_SUB[@]}"} \
    --resource-group "${RESOURCE_GROUP}" \
    --name "${CLUSTER_NAME}" \
    --query provisioningState -o tsv 2>/dev/null || echo "")
  if [[ "${PROVISIONING_STATE}" == "Succeeded" ]]; then
    echo "  ✅ provisioningState=Succeeded (after ${i} polls)"
    break
  fi
  echo "  provisioningState=${PROVISIONING_STATE:-<unknown>} (attempt ${i}/60)"
  sleep 10
done
if [[ "${PROVISIONING_STATE}" != "Succeeded" ]]; then
  echo "ERROR: AKS cluster ${CLUSTER_NAME} never reached provisioningState=Succeeded (last=${PROVISIONING_STATE:-<unknown>})" >&2
  exit 1
fi

verify_managed_gwie() {
  GATEWAY_API_INSTALLATION=$(az aks show ${AZ_SUB[@]+"${AZ_SUB[@]}"} \
    --resource-group "${RESOURCE_GROUP}" \
    --name "${CLUSTER_NAME}" \
    --query ingressProfile.gatewayApi.installation -o tsv)
  if [[ "${GATEWAY_API_INSTALLATION}" != "InferenceExtension" ]]; then
    echo "Expected Gateway API installation mode InferenceExtension; found ${GATEWAY_API_INSTALLATION:-<unset>}." >&2
    exit 1
  fi
}
run_provider_hook verify_cluster

echo "=== Fetching kubeconfig ==="
# --admin: on an Entra ID cluster the user credentials sign in through
# kubelogin, and the runner identity would also need a Kubernetes role on the
# cluster. The local admin account keeps the cluster-admin access the suite
# has always had.
az aks get-credentials ${AZ_SUB[@]+"${AZ_SUB[@]}"} \
  --resource-group "${RESOURCE_GROUP}" \
  --name "${CLUSTER_NAME}" \
  --admin \
  --overwrite-existing

echo "=== Waiting for all nodes to be Ready ==="
kubectl wait --for=condition=ready nodes --all --timeout=300s

# ─────────────────────────────────────────────────────────────────────────
# Cilium dataplane readiness gate.
#
# Nodes can report Ready while cilium-agent on them is still mid-bootstrap
# (CRD registration, identity allocator init, eBPF map load). Subsequent
# install-components.sh + the netpol e2e suite both assume policy
# compilation is functional from the moment they start, so block until
# every cilium-agent pod is Ready and the cilium-operator rollout has
# converged. This is cluster-bring-up readiness only — it does NOT
# guarantee per-pod policy compilation latency once workloads are
# scheduled (that's still up to the AKS managed Cilium engine and is
# what the netpol suite's canary loop tolerates with a 10m budget).
# ─────────────────────────────────────────────────────────────────────────
echo "=== Waiting for cilium-agent DaemonSet rollout ==="
kubectl -n kube-system rollout status daemonset/cilium --timeout=300s

echo "=== Waiting for cilium-operator Deployment rollout ==="
kubectl -n kube-system rollout status deployment/cilium-operator --timeout=180s

echo "=== Waiting for every cilium-agent pod to report Ready ==="
kubectl -n kube-system wait --for=condition=ready pod \
  -l k8s-app=cilium --timeout=300s

# ─────────────────────────────────────────────────────────────────────────
# Cluster-prep components (KEDA + Gateway API base CRDs + Istio)
#
# These pieces sit BETWEEN cluster creation and application install:
# they are infrastructure prerequisites every E2E run needs, and on AKS
# some of them are sourced from managed add-ons enabled at cluster-create
# time (KEDA, base Gateway API CRDs). Installing them here keeps the
# upstream and azure provider paths converging into the SAME end state
# before install-components.sh runs — that script is therefore
# provider-agnostic and never has to branch on E2E_PROVIDER for these
# components.
#
# The managed Gateway API CRDs are enabled for every cluster; wait for them
# to be served and fall back to the upstream CRDs if needed. The provider only
# selects managed KEDA (`azure`) or Helm-installed KEDA (`upstream`). The
# upstream path installs Istio via istioctl; App Routing owns its control plane
# and receives only the Istio configuration CRDs and read-only CRD access.
#
# Istio prerequisites are installed here (rather than in
# install-components.sh's phase1-base) so the productionstack umbrella chart
# can install in parallel with KAITO et al. without racing on the EnvoyFilter
# CRD or the selected control plane.
#
# install-components.sh installs the upstream GAIE CRDs for the upstream
# provider. Azure instead uses AKS's managed Inference Extension and its
# protected InferencePool CRD.
# ─────────────────────────────────────────────────────────────────────────

# Validate the versions required by this section. Defaults can be sourced
# from versions.env via run-e2e-local.sh / CI before calling this script.
: "${GATEWAY_API_VERSION:?GATEWAY_API_VERSION is not set. Source versions.env or export it before calling this script.}"
: "${KEDA_VERSION:?KEDA_VERSION is not set. Source versions.env or export it before calling this script.}"
: "${ISTIO_VERSION:?ISTIO_VERSION is not set. Source versions.env or export it before calling this script.}"

# Ensure helm is available for the upstream KEDA install. (Prep is done
# sequentially before fan-out so all parallel tasks see helm on PATH.)
if ! command -v helm &>/dev/null; then
  echo "=== Installing helm ==="
  curl -fsSL https://raw.githubusercontent.com/helm/helm/main/scripts/get-helm-4 | bash
fi

# Ensure istioctl is available before fan-out so the parallel install
# task does not need to download it under a forked subshell.
prepare_upstream_istio_cli() {
  if ! command -v istioctl &>/dev/null; then
    echo "=== Installing istioctl ${ISTIO_VERSION} ==="
    curl -L https://istio.io/downloadIstio | ISTIO_VERSION="${ISTIO_VERSION}" sh -
    export PATH="${PWD}/istio-${ISTIO_VERSION}/bin:${PATH}"
  fi
  echo "Using istioctl: $(command -v istioctl)"
}
run_provider_hook prepare_istio_cli

# Source the shared run_phase / fmt_dur helpers so KEDA, Gateway API
# CRDs, and Istio can install concurrently.
# shellcheck source=lib-parallel.sh
source "${SCRIPT_DIR}/lib-parallel.sh"

# ── KEDA ──────────────────────────────────────────────────────────────────
verify_managed_keda() {
  echo "=== Verifying managed KEDA add-on in ${KEDA_NAMESPACE} ==="
  kubectl -n "${KEDA_NAMESPACE}" rollout status deployment/keda-operator --timeout=180s || true
  kubectl -n "${KEDA_NAMESPACE}" rollout status deployment/keda-operator-metrics-apiserver --timeout=180s || true
}

install_helm_keda() {
  echo "=== Installing KEDA ${KEDA_VERSION} via Helm into ${KEDA_NAMESPACE} ==="
  helm repo add kedacore https://kedacore.github.io/charts 2>/dev/null || true
  helm repo update kedacore
  helm upgrade --install keda kedacore/keda \
    --version "${KEDA_VERSION}" \
    --namespace "${KEDA_NAMESPACE}" \
    --create-namespace \
    --wait --timeout=300s
  echo "⏳ Waiting for KEDA operator..."
  kubectl -n "${KEDA_NAMESPACE}" rollout status deployment/keda-operator --timeout=180s || true
  kubectl -n "${KEDA_NAMESPACE}" rollout status deployment/keda-operator-metrics-apiserver --timeout=180s || true
}

install_provider_keda() {
  run_provider_hook install_keda
}

# ── Gateway API base CRDs ────────────────────────────────────────────────
install_gateway_api_crds() {
  echo "=== Verifying managed Gateway API CRDs are served ==="
  local served=0
  for _ in $(seq 1 30); do
    if kubectl get crd gateways.gateway.networking.k8s.io >/dev/null 2>&1; then
      echo "  ✅ gateways CRD is served by the managed add-on"
      served=1
      break
    fi
    sleep 2
  done
  if [[ "${served}" -ne 1 ]]; then
    echo "  ❌ Managed Gateway API CRDs not present after 60s — falling back to upstream install"
    kubectl apply -f "https://github.com/kubernetes-sigs/gateway-api/releases/download/${GATEWAY_API_VERSION}/standard-install.yaml"
  fi
}

# ── App Routing Istio API prerequisites ─────────────────────────────────
# App Routing does not officially support arbitrary EnvoyFilters. This
# E2E-only compatibility setup exercises the existing modelharness charts
# against managed istiod while the production integration is being replaced
# with supported Gateway APIs. Never ship this role as production setup.
install_app_routing_istio_prereqs() {
  if ! command -v yq &>/dev/null; then
    echo "yq is required to extract the EnvoyFilter CRD for App Routing." >&2
    return 1
  fi

  echo "⏳ Waiting for the App Routing default-domain certificate CRD..."
  kubectl wait --for=condition=Established \
    crd/defaultdomaincertificates.approuting.kubernetes.azure.com \
    --timeout=300s

  echo "=== Installing Istio ${ISTIO_VERSION} EnvoyFilter CRD for App Routing ==="
  curl -fsSL \
    "https://raw.githubusercontent.com/istio/istio/${ISTIO_VERSION}/manifests/charts/base/files/crd-all.gen.yaml" \
    | yq 'select(.metadata.name == "envoyfilters.networking.istio.io")' \
    | kubectl apply -f -
  kubectl wait --for=condition=Established \
    crd/envoyfilters.networking.istio.io --timeout=180s

  echo "=== Granting E2E-only managed istiod access to EnvoyFilters ==="
  kubectl apply -f - <<'EOF'
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: e2e-app-routing-envoyfilter-reader
  labels:
    app.kubernetes.io/part-of: production-stack-e2e
rules:
  - apiGroups: ["networking.istio.io"]
    resources: ["envoyfilters"]
    verbs: ["get", "list", "watch"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: e2e-app-routing-envoyfilter-reader
  labels:
    app.kubernetes.io/part-of: production-stack-e2e
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: e2e-app-routing-envoyfilter-reader
subjects:
  - kind: ServiceAccount
    name: istiod
    namespace: aks-istio-system
EOF
}

# install-components.sh installs the upstream GAIE CRDs only for the upstream
# provider. Azure uses the AKS-managed Inference Extension configured above.

# ── Istio control plane ──────────────────────────────────────────────────
# Install the istiod control plane (Istio core CRDs + namespace + istiod
# Deployment) into istio-system. The EnvoyFilter CRD that the
# productionstack BBR subchart depends on is part of "Istio core" and is
# therefore Established before istiod's rollout completes.
install_istio() {
  echo "=== Installing Istio ${ISTIO_VERSION} ==="
  istioctl install \
    --set profile=minimal \
    --set hub=docker.io/istio \
    --set tag="${ISTIO_VERSION}" \
    --set "values.pilot.env.ENABLE_GATEWAY_API_INFERENCE_EXTENSION=true" \
    -y

  echo "⏳ Waiting for istiod..."
  kubectl -n istio-system rollout status deployment/istiod --timeout=300s
}

# Fan out the three independent installs in parallel. They share no
# runtime state and each writes to a distinct set of API objects, so the
# longest task gates this phase.
setup_provider_istio() {
  run_provider_hook setup_istio
}

CLUSTER_PREP_TASKS=(install_provider_keda install_gateway_api_crds setup_provider_istio)
run_phase cluster-prep "${CLUSTER_PREP_TASKS[@]}"

echo ""
echo "✅ AKS cluster ${CLUSTER_NAME} is ready."
echo ""
kubectl get nodes -o wide

print_timing_summary "setup-cluster.sh timing summary"
