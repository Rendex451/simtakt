#!/usr/bin/env bash
# Собирает просмотрщик на этой машине, кладёт его на служебную ноду и поднимает nginx в k3s.
# Запускать на ноутбуке, где уже работал npm install в 04-viewer.
set -euo pipefail
cd "$(dirname "$0")"
source ../config.env
: "${K3S_SERVER_HOST:?укажите адрес служебной ноды}"
HOST="${SSH_USER}@${K3S_SERVER_HOST}"

echo "1. Сборка"
(cd ../04-viewer && npm run build)

echo "2. Копирование на ${HOST}:${VIEWER_DIR}"
ssh -t "$HOST" "sudo mkdir -p ${VIEWER_DIR} && sudo chown \$(id -u):\$(id -g) ${VIEWER_DIR}"
scp -r ../04-viewer/dist/. "${HOST}:${VIEWER_DIR}/"

echo "3. Развёртывание в k3s"
kubectl apply -f ../03-session/namespace.yaml
envsubst '${SERVICE_NODE} ${VIEWER_DIR} ${VIEWER_NODEPORT}' < viewer.yaml.tpl | kubectl apply -f -
kubectl -n aura-proto rollout status deploy/aura-viewer --timeout=120s

echo
echo "Просмотрщик: http://${K3S_SERVER_HOST}:${VIEWER_NODEPORT}/?server=<IP пода сессии>"
echo "Обновить страницу после правок: просто запустить этот скрипт ещё раз."
