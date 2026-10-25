#!/bin/sh
# Подставляет параметры стенда в манифест спайка и печатает результат:
#   ./render.sh t001-gpu.yaml | kubectl apply -f -
# Подставляются только перечисленные переменные: $(POD_IP) и переменные
# shell внутри команд контейнеров остаются как есть.
set -eu
: "${NODE:?задайте NODE — имя GPU-ноды}"
: "${GPU_UUID:?задайте GPU_UUID — UUID карты из nvidia-smi -L}"
export GPU2_UUID="${GPU2_UUID:-}"
export ISAAC_SIM_IMAGE="${ISAAC_SIM_IMAGE:-nvcr.io/nvidia/isaac-sim:5.1.0}"
export ISAAC_LAB_IMAGE="${ISAAC_LAB_IMAGE:-nvcr.io/nvidia/isaac-lab:2.3.2}"
export AURA_UID="${AURA_UID:-1234}"
export SESSION="${SESSION:-a}"
envsubst '$NODE $GPU_UUID $GPU2_UUID $ISAAC_SIM_IMAGE $ISAAC_LAB_IMAGE $AURA_UID $SESSION' < "$1"
