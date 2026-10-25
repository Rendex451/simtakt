#!/usr/bin/env bash
# Запускать на каждой GPU-ноде: K3S_TOKEN=<токен> ./install-agent.sh
# Адрес ноды берётся с интерфейса NetBird — адреса машин не меняются.
set -euo pipefail
source "$(dirname "$0")/../config.env"
: "${K3S_TOKEN:?задай K3S_TOKEN из вывода install-server.sh}"
NB_IP=$(ip -4 -o addr show "$NB_IFACE" | awk '{print $4}' | cut -d/ -f1)
[[ -n "$NB_IP" ]] || { echo "Нет адреса на $NB_IFACE" >&2; exit 1; }

curl -sfL https://get.k3s.io | K3S_URL="https://${K3S_SERVER_IP}:6443" K3S_TOKEN="${K3S_TOKEN}" \
  INSTALL_K3S_EXEC="agent --node-ip ${NB_IP} --flannel-iface ${NB_IFACE} --node-label aura.dev/gpu=true" sh -

if sudo grep -q nvidia /var/lib/rancher/k3s/agent/etc/containerd/config.toml; then
  echo "OK: k3s нашёл runtime nvidia"
else
  echo "ВНИМАНИЕ: runtime nvidia не найден — перезапусти k3s-agent после установки nvidia-container-toolkit"
fi
echo "Откат при необходимости: /usr/local/bin/k3s-agent-uninstall.sh"
