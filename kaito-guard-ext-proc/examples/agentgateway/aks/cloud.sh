#!/usr/bin/env bash
set -euo pipefail
: "${SUBSCRIPTION:?}" "${AKS_RG:?}" "${AKS_NAME:?}" "${ACR_RG:?}" "${ACR:?}"
cd "$(dirname "$0")"
ctx=${KUBE_CONTEXT:-$AKS_NAME}
k=(kubectl --context "$ctx")
ns=guardrail-demo
case ${1:-} in
  discover)
    az aks show --subscription "$SUBSCRIPTION" -g "$AKS_RG" -n "$AKS_NAME" \
      --query '{cluster:name,k8s:kubernetesVersion,webAppRouting:ingressProfile.webAppRouting,mesh:serviceMeshProfile.mode}'
    "${k[@]}" get nodes
    api=$("${k[@]}" api-resources -o name)
    for r in gatewayclasses.gateway.networking.k8s.io ingressclasses.networking.k8s.io gateways.gateway.networking.k8s.io; do
      if grep -Fxq "$r" <<<"$api"; then "${k[@]}" get "$r" -A -o wide; else echo "Not served: $r"; fi
    done
    "${k[@]}" get deploy -A -o json | jq -r '.items[] | select((.metadata.namespace + "/" + .metadata.name) | test("app-routing|app-routing-system|aks-istio|istiod|agentgateway";"i")) | [.metadata.namespace,.metadata.name,([.spec.template.spec.containers[].image]|join(","))] | @tsv'
    "${k[@]}" get crd -o json | jq -r '.items[] | select(.spec.group|test("gateway|approuting|istio|nginx")) | [.metadata.name,([.spec.versions[]|select(.served)|.name]|join(",")),([.spec.versions[].schema|..|objects|keys[]|select(test("extProc|externalProcessing|fullDuplexStreamed|failureMode";"i"))]|unique|join(","))] | @tsv'
    ;;
  build)
    registry=$(az acr show --subscription "$SUBSCRIPTION" -g "$ACR_RG" -n "$ACR" --query loginServer -o tsv)
    [[ $registry == "$ACR.azurecr.io" ]]
    root=$(git rev-parse --show-toplevel)
    rev=$(git rev-parse HEAD)
    d=$(mktemp -d)
    trap 'rm -rf -- "$d/context"; rmdir "$d"' EXIT
    mkdir "$d/context"
    git -C "$root" archive "$rev" docker/Dockerfile.kaito-guard-ext-proc kaito-guard-ext-proc/setup.py kaito-guard-ext-proc/ext_proc | tar -x -C "$d/context"
    (cd "$d/context" && az acr build --subscription "$SUBSCRIPTION" -r "$ACR" -t "kaito-guard-ext-proc:$rev" -f docker/Dockerfile.kaito-guard-ext-proc .)
    # Verify a real kubelet pull in the authorized namespace, not a role-name guess.
    pod="guard-demo-pull-$(date +%s)"
    "${k[@]}" -n "$ns" run "$pod" --image="$registry/kaito-guard-ext-proc:$rev" --image-pull-policy=Always \
      --restart=Never --command -- python -c 'import ext_proc.server'
    if ! "${k[@]}" -n "$ns" wait "pod/$pod" --for=jsonpath='{.status.phase}'=Succeeded --timeout=120s; then
      "${k[@]}" -n "$ns" describe "pod/$pod"
      exit 1
    fi
    "${k[@]}" -n "$ns" delete pod "$pod"
    ;;
  deploy)
    rev=$(git rev-parse HEAD)
    digest=$(az acr repository show --subscription "$SUBSCRIPTION" -n "$ACR" --image "kaito-guard-ext-proc:$rev" --query digest -o tsv)
    [[ $digest == sha256:* ]]
    args=()
    if [[ -n ${MODEL_HOST:-} ]]; then
      "${k[@]}" -n "$ns" get secret guard-demo-model -o name
      args=(--set-string "modelHost=$MODEL_HOST" --set-string "modelAuthHeader=${MODEL_AUTH_HEADER:-api-key}")
    fi
    helm upgrade --install guard-demo . --kube-context "$ctx" -n "$ns" --wait --timeout 5m \
      --set-string "processorImage=$ACR.azurecr.io/kaito-guard-ext-proc@$digest" "${args[@]}"
    ;;
  model)
    for mode in model model-sse; do
      "${k[@]}" -n "$ns" exec "deploy/guard-demo-$mode" -c processor -- python /demo/client.py "$mode" ${MODEL_ID:+"$MODEL_ID"}
    done
    ;;
  *) echo "usage: bash cloud.sh discover|build|deploy|model" >&2; exit 2 ;;
esac
