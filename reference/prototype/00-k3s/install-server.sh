#!/usr/bin/env bash
# Запускать на служебной ноде (без GPU).
set -euo pipefail
source "$(dirname "$0")/../config.env"
: "${K3S_SERVER_HOST:?укажите DNS-имя или IPv4 сервера k3s}"

args=(server --disable servicelb --tls-san "$K3S_SERVER_HOST"
  --cluster-cidr "$CLUSTER_CIDR" --service-cidr "$SERVICE_CIDR" --write-kubeconfig-mode 644)
[[ -z "${NODE_IP:-}" ]] || args+=(--node-ip "$NODE_IP")
[[ -z "${FLANNEL_IFACE:-}" ]] || args+=(--flannel-iface "$FLANNEL_IFACE")
curl -sfL https://get.k3s.io | sh -s - "${args[@]}"

echo
echo "Токен для подключения агентов:"
sudo cat /var/lib/rancher/k3s/server/node-token
echo "kubeconfig: /etc/rancher/k3s/k3s.yaml (адрес сервера в копии заменить на ${K3S_SERVER_HOST})"
