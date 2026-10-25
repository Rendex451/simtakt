#!/usr/bin/env bash
# Проверки после 03-session/up.sh. Запускать с машины пользователя: включён NetBird,
# настроен kubectl. Именно отсюда потом будет открываться стрим.
set -uo pipefail
source "$(dirname "$0")/../config.env"
pass() { printf '  \033[32mOK\033[0m   %s\n' "$1"; }
fail() { printf '  \033[31mFAIL\033[0m %s\n' "$1"; FAILED=1; }
FAILED=0

echo "1. GPU объявлены с учётом time-slicing"
GPUS=$(kubectl get node "$GPU_NODE" -o jsonpath='{.status.allocatable.nvidia\.com/gpu}')
[[ "$GPUS" == "$GPU_REPLICAS" ]] && pass "$GPU_NODE: nvidia.com/gpu = $GPUS" \
  || fail "$GPU_NODE: nvidia.com/gpu = '${GPUS}', ожидалось $GPU_REPLICAS"

echo "2. Сессии готовы, стоят на $GPU_NODE и получили адреса из сети подов ноды"
CIDR=$(kubectl get node "$GPU_NODE" -o jsonpath='{.spec.podCIDR}')
declare -A IPS
for name in session-a session-b; do
  ready=$(kubectl -n aura-proto get pod "$name" -o jsonpath='{.status.conditions[?(@.type=="Ready")].status}')
  ip=$(kubectl -n aura-proto get pod "$name" -o jsonpath='{.status.podIP}')
  IPS[$name]="$ip"
  inside=$(python3 -c "import ipaddress,sys; print(ipaddress.ip_address(sys.argv[1]) in ipaddress.ip_network(sys.argv[2]))" "$ip" "$CIDR" 2>/dev/null)
  [[ "$ready" == "True" && "$inside" == "True" ]] && pass "$name: Ready, $ip внутри $CIDR" \
    || fail "$name: Ready=${ready:-?}, адрес ${ip:-?}, сеть ноды ${CIDR:-?}"
done

echo "3. Маршрут NetBird до сети подов"
if command -v netbird >/dev/null; then
  netbird networks ls 2>/dev/null | grep -q "$CLUSTER_CIDR" && pass "маршрут $CLUSTER_CIDR виден в netbird networks ls" \
    || fail "маршрута $CLUSTER_CIDR нет в netbird networks ls — см. 02-netbird/show-routes.sh"
  probe="${IPS[session-a]:-}"
  if [[ -n "$probe" ]]; then
    dev=$(ip route get "$probe" 2>/dev/null | grep -o 'dev [^ ]*' | head -1 | cut -d' ' -f2)
    [[ "$dev" == "$NB_IFACE" ]] && pass "трафик к $probe идёт через $NB_IFACE" \
      || fail "трафик к $probe идёт через '${dev:-?}', а не $NB_IFACE — сеть подов перехватывает другой VPN"
  fi
else
  echo "   netbird CLI не найден на этой машине, шаг пропущен"
fi

echo "4. Доступность сессий с этой машины (TCP)"
for name in session-a session-b; do
  ip="${IPS[$name]}"
  curl -sf --max-time 5 "http://${ip}:8111/health" >/dev/null \
    && pass "$name $ip:8111 /health (scene_server)" || fail "$name $ip:8111 /health не отвечает"
  timeout 5 bash -c "</dev/tcp/${ip}/49100" 2>/dev/null \
    && pass "$name $ip:49100 сигнализация открыта" || fail "$name $ip:49100 недоступен"
done
echo "   UDP 47998 так не проверить: его проверяет сам стрим (картинка есть = медиа доходит)."

echo "5. MTU по пути до пода"
ip="${IPS[session-a]}"
if ping -c1 -W2 -M do -s 1172 "$ip" >/dev/null 2>&1; then
  pass "пакеты 1200 байт доходят до $ip без фрагментации"
else
  fail "пакет 1200 байт до $ip не прошёл: возможна проблема MTU (или ICMP закрыт политикой NetBird)"
fi

echo "6. Видеопамять на GPU с двумя сессиями"
kubectl -n aura-proto exec session-a -- nvidia-smi --query-gpu=name,memory.used,memory.total,utilization.gpu \
  --format=csv,noheader 2>/dev/null || echo "   nvidia-smi в контейнере недоступен — посмотри на самой ноде"

echo
[[ $FAILED == 0 ]] && echo "Сетевая часть в порядке. Дальше — проверка стрима клиентом (README, шаг 6)." \
  || echo "Есть ошибки — см. раздел «Если не работает» в README."
