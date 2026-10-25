#!/usr/bin/env bash
# Запускать там, где есть kubectl и helm с доступом к кластеру.
set -euo pipefail
cd "$(dirname "$0")"
source ../config.env

# k3s сам создаёт RuntimeClass nvidia, когда находит nvidia-container-runtime; создаём, только если его нет
kubectl get runtimeclass nvidia >/dev/null 2>&1 || kubectl apply -f runtimeclass.yaml

# Чарт device plugin по умолчанию ставит поды только на ноды с метками Node Feature Discovery.
# NFD у нас нет, поэтому ставим нужную метку на GPU-ноды сами.
kubectl label nodes -l aura.dev/gpu=true nvidia.com/gpu.present=true --overwrite

envsubst < time-slicing.yaml.tpl > /tmp/aura-time-slicing.yaml
helm repo add nvdp https://nvidia.github.io/k8s-device-plugin >/dev/null 2>&1 || true
helm repo update nvdp
helm upgrade -i nvdp nvdp/nvidia-device-plugin \
  --version "${DEVICE_PLUGIN_VERSION}" \
  --namespace nvidia-device-plugin --create-namespace \
  --set runtimeClassName=nvidia \
  --set-string nodeSelector."aura\.dev/gpu"=true \
  --set-file config.map.config=/tmp/aura-time-slicing.yaml

echo "Ждём, пока device plugin объявит GPU..."
sleep 60
kubectl get nodes -l aura.dev/gpu=true \
  -o custom-columns='NODE:.metadata.name,GPU:.status.allocatable.nvidia\.com/gpu'
echo "Ожидается GPU = ${GPU_REPLICAS} на каждой GPU-ноде."
