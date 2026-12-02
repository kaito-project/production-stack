#!/usr/bin/env bash
set -euo pipefail
: "${KUBE_CONTEXT:?set KUBE_CONTEXT to the intended cluster}"
k=(kubectl --context "$KUBE_CONTEXT" -n guardrail-demo)
d=$(mktemp -d)
pid=
stop_forward() {
  if [[ -n $pid ]]; then kill "$pid" 2>/dev/null || true; wait "$pid" 2>/dev/null || true; pid=; fi
}
trap 'stop_forward; rm -f "$d/log" "$d/body"; rmdir "$d"' EXIT
for mode in redact block sse offline; do
  "${k[@]}" rollout status deployment/"guard-demo-$mode" --timeout=180s
  if [[ -n ${MANAGED_PORT:-} ]]; then
    port=$MANAGED_PORT
  else
  "${k[@]}" port-forward --address 127.0.0.1 svc/"guard-demo-$mode" :8080 >"$d/log" 2>&1 &
  pid=$!
  port=
  for ((i=0;i<100;i++)); do
    port=$(sed -n 's/^Forwarding from 127\.0\.0\.1:\([0-9]*\) .*/\1/p' "$d/log")
    [[ -n $port ]] && break
    kill -0 "$pid" || { cat "$d/log" >&2; exit 1; }
    sleep .1
  done
  : "${port:?port-forward not ready}"
  fi
  extra=()
  if [[ -n ${MANAGED_PORT:-} ]]; then
    extra=(-H "Host: ${DEMO_HOST:?}" -H "x-demo-mode: $mode")
  fi
  base="http://127.0.0.1:$port"
  [[ $(curl -sS --max-time 10 "${extra[@]}" -o /dev/null -w '%{http_code}' "$base/does-not-match") == 404 ]]
  data='{}'
  if [[ $mode == sse ]]; then data='{"stream":true}'; fi
  post=(curl -sS --max-time 20 "${extra[@]}" -H 'Content-Type: application/json' --data "$data" -o "$d/body" -w '%{http_code}' "$base/v1/chat/completions")
  status=$("${post[@]}")
  case $mode in
    redact) [[ $status == 200 ]]; jq -e '.choices[0].message.content == "hello [REDACTED]"' "$d/body" >/dev/null
      [[ $("${post[@]}" -H 'X-Demo-Case: allow') == 200 ]]
      jq -e '.choices[0].message.content == "hello safe"' "$d/body" >/dev/null
      [[ $("${post[@]}" -H 'X-Demo-Case: chunked') == 200 ]]
      jq -e '.choices[0].message.content == "hello [REDACTED]"' "$d/body" >/dev/null
      echo "PASS: chunked buffered redaction" ;;
    offline) [[ $status =~ ^5[0-9][0-9]$ ]]; ! grep -Fq 'hello secret' "$d/body" || exit 1 ;;
    block) [[ $status == 403 && $(cat "$d/body") == 'Demo blocked.' ]] ;;
    sse)
      [[ $status == 200 && $(grep -Fxc 'data: [DONE]' "$d/body") == 1 ]]
      sed -n '/^data: {/s/^data: //p' "$d/body" | jq -se '[.[].choices[].delta.content // ""] | join("") == "hello [REDACTED]"' >/dev/null
      status=$("${post[@]}" -H 'X-Demo-Case: incomplete')
      [[ $status == 200 && ! -s "$d/body" ]]
      if [[ -z ${MANAGED_PORT:-} ]]; then
        "${k[@]}" exec deploy/guard-demo-sse -c processor -- python /demo/client.py gated
      fi
      ;;
  esac
  echo "PASS: $mode"
  stop_forward
done
