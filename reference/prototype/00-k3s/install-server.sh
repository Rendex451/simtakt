#!/usr/bin/env bash
# Запускать на служебной ноде (без GPU). Ноды кластера общаются по NetBird-адресам,
# flannel (vxlan) идёт поверх интерфейса NetBird. servicelb выключен: он не нужен.
set -euo pipefail
source "$(dirname "$0")/../config.env"
NB_IP=$(ip -4 -o addr show "$NB_IFACE" | awk '{print $4}' | cut -d/ -f1)
[[ "$NB_IP" == "$K3S_SERVER_IP" ]] || { echo "Адрес $NB_IFACE ($NB_IP) не совпадает с K3S_SERVER_IP ($K3S_SERVER_IP)" >&2; exit 1; }

curl -sfL https://get.k3s.io | INSTALL_K3S_EXEC="server \
  --disable servicelb \
  --node-ip ${NB_IP} \
  --flannel-iface ${NB_IFACE} \
  --cluster-cidr ${CLUSTER_CIDR} \
  --service-cidr ${SERVICE_CIDR} \
  --write-kubeconfig-mode 644" sh -

echo
echo "Токен для подключения агентов:"
sudo cat /var/lib/rancher/k3s/server/node-token
echo "kubeconfig: /etc/rancher/k3s/k3s.yaml (адрес сервера в нём заменить на ${K3S_SERVER_IP})"
