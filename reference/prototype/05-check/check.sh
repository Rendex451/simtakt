#!/usr/bin/env bash
# Проверки после 03-session/up.sh. Запускать с машины клиента с настроенным kubectl.
set -uo pipefail
source "$(dirname "$0")/../config.env"
pass() { printf '  \033[32mOK\033[0m   %s\n' "$1"; }
warn() { printf '  \033[33mWARN\033[0m %s\n' "$1"; }
fail() { printf '  \033[31mFAIL\033[0m %s\n' "$1"; FAILED=1; }
FAILED=0

echo "1. GPU объявлены с учётом time-slicing"
GPUS=$(kubectl get node "$GPU_NODE" -o jsonpath='{.status.allocatable.nvidia\.com/gpu}')
[[ "$GPUS" == "$GPU_REPLICAS" ]] && pass "$GPU_NODE: nvidia.com/gpu = $GPUS" \
  || fail "$GPU_NODE: nvidia.com/gpu = '${GPUS}', ожидалось $GPU_REPLICAS"

echo "2. Сессии готовы на $GPU_NODE и получили IP-адреса"
declare -A IPS
for name in session-a session-b; do
  ready=$(kubectl -n aura-proto get pod "$name" -o jsonpath='{.status.conditions[?(@.type=="Ready")].status}')
  node=$(kubectl -n aura-proto get pod "$name" -o jsonpath='{.spec.nodeName}')
  ip=$(kubectl -n aura-proto get pod "$name" -o jsonpath='{.status.podIP}')
  IPS[$name]="$ip"
  [[ "$ready" == "True" && "$node" == "$GPU_NODE" && -n "$ip" ]] && pass "$name: Ready, $node, $ip" \
    || fail "$name: Ready=${ready:-?}, нода ${node:-?}, адрес ${ip:-?}"
done

echo "3. Доступность сессий с этой машины (TCP)"
for name in session-a session-b; do
  ip="${IPS[$name]}"
  [[ -n "$ip" ]] || continue
  curl -sf --max-time 5 "http://${ip}:8111/health" >/dev/null \
    && pass "$name $ip:8111 /health (scene_server)" || fail "$name $ip:8111 /health не отвечает"
  timeout 5 bash -c '</dev/tcp/$1/49100' _ "$ip" 2>/dev/null \
    && pass "$name $ip:49100 сигнализация открыта" || fail "$name $ip:49100 недоступен"
done
echo "   UDP 47998 так не проверить: его проверяет сам стрим (картинка есть = медиа доходит)."

echo "4. Диагностика MTU по пути до пода"
ip="${IPS[session-a]}"
if [[ -n "$ip" ]] && ping -c1 -W2 -M do -s 1172 "$ip" >/dev/null 2>&1; then
  pass "пакеты 1200 байт доходят до $ip без фрагментации"
else
  warn "ICMP-проверка MTU до ${ip:-пода} не прошла. Проверьте поток клиентом."
fi

echo "5. Видеопамять на GPU с двумя сессиями"
kubectl -n aura-proto exec session-a -- nvidia-smi --query-gpu=name,memory.used,memory.total,utilization.gpu \
  --format=csv,noheader 2>/dev/null || echo "   nvidia-smi в контейнере недоступен — посмотри на самой ноде"

echo
[[ $FAILED == 0 ]] && echo "Сетевая часть в порядке. Дальше — проверка стрима клиентом (README, шаг 6)." \
  || echo "Есть ошибки — см. раздел «Если не работает» в README."
exit "$FAILED"
