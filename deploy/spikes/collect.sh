#!/bin/sh
# Собирает состояние, коды выхода и логи всех подов спайков в один файл:
#   ./collect.sh > results-$(date +%F).txt
set -u
NS=aura-spike
echo "### kubectl get pods -o wide"
kubectl -n "$NS" get pods -o wide
for p in $(kubectl -n "$NS" get pods -o name); do
  echo
  echo "################ $p"
  kubectl -n "$NS" get "$p" -o go-template='{{range .status.initContainerStatuses}}init {{.name}}: restarts={{.restartCount}} state={{.state}} last={{.lastState}}{{"\n"}}{{end}}{{range .status.containerStatuses}}{{.name}}: ready={{.ready}} restarts={{.restartCount}} state={{.state}} last={{.lastState}}{{"\n"}}{{end}}podIP={{.status.podIP}}{{"\n"}}'
  echo "--- events"
  kubectl -n "$NS" get events --field-selector "involvedObject.name=${p#pod/}" \
    -o custom-columns=TYPE:.type,REASON:.reason,MESSAGE:.message --no-headers
  for c in $(kubectl -n "$NS" get "$p" -o jsonpath='{.spec.initContainers[*].name} {.spec.containers[*].name}'); do
    echo "--- logs $c (tail 80)"
    kubectl -n "$NS" logs "$p" -c "$c" --tail=80 2>&1
  done
done
