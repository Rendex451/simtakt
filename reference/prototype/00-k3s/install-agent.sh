#!/usr/bin/env bash
# Запускать на каждой GPU-ноде: K3S_TOKEN=<токен> ./install-agent.sh
set -euo pipefail
source "$(dirname "$0")/../config.env"
: "${K3S_TOKEN:?задай K3S_TOKEN из вывода install-server.sh}"
: "${K3S_SERVER_HOST:?укажите DNS-имя или IPv4 сервера k3s}"

args=(agent --node-label aura.dev/gpu=true)
[[ -z "${NODE_IP:-}" ]] || args+=(--node-ip "$NODE_IP")
[[ -z "${FLANNEL_IFACE:-}" ]] || args+=(--flannel-iface "$FLANNEL_IFACE")
curl -sfL https://get.k3s.io | K3S_URL="https://${K3S_SERVER_HOST}:6443" K3S_TOKEN="$K3S_TOKEN" sh -s - "${args[@]}"

if sudo grep -q nvidia /var/lib/rancher/k3s/agent/etc/containerd/config.toml; then
  echo "OK: k3s нашёл runtime nvidia"
else
  echo "ВНИМАНИЕ: runtime nvidia не найден — перезапусти k3s-agent после установки nvidia-container-toolkit"
fi
echo "Откат при необходимости: /usr/local/bin/k3s-agent-uninstall.sh"
