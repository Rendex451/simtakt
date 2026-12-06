#!/usr/bin/env bash
# Поднимает две тестовые сессии на одной GPU-ноде и печатает их адреса.
set -euo pipefail
cd "$(dirname "$0")"
source ../config.env

kubectl apply -f namespace.yaml
kubectl -n aura-proto create configmap scene-server \
  --from-file=scene_server.py=scene_server.py --dry-run=client -o yaml | kubectl apply -f -

for name in session-a session-b; do
  SESSION_NAME="$name" envsubst '${SESSION_NAME} ${GPU_NODE} ${ISAAC_SIM_IMAGE}' < session.yaml.tpl | kubectl apply -f -
done

echo "Ждём готовности (первый старт Isaac Sim может занять несколько минут)..."
kubectl -n aura-proto wait --for=condition=Ready pod/session-a pod/session-b --timeout=20m

echo
echo "Сессии готовы. Клиенту нужен доступ к IP подов:"
for name in session-a session-b; do
  ip=$(kubectl -n aura-proto get pod "$name" -o jsonpath='{.status.podIP}')
  echo "  $name  $ip   просмотрщик: http://localhost:5173/?server=$ip"
  if [[ -n "$K3S_SERVER_HOST" ]]; then
    echo "    просмотрщик в кластере: http://${K3S_SERVER_HOST}:${VIEWER_NODEPORT}/?server=$ip"
  fi
done
