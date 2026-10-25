#!/usr/bin/env bash
# Проверка машины перед установкой k3s: ничего не меняет, только смотрит.
# Использование: ./preflight.sh server|agent
set -uo pipefail
source "$(dirname "$0")/../config.env"
ROLE="${1:?укажи роль: server или agent}"
ok()   { printf '  \033[32mOK\033[0m   %s\n' "$1"; }
warn() { printf '  \033[33mWARN\033[0m %s\n' "$1"; }
bad()  { printf '  \033[31mFAIL\033[0m %s\n' "$1"; FAILED=1; }
FAILED=0

echo "Интерфейс NetBird"
NB_IP=$(ip -4 -o addr show "$NB_IFACE" 2>/dev/null | awk '{print $4}' | cut -d/ -f1)
if [[ -n "$NB_IP" ]]; then ok "$NB_IFACE: $NB_IP"; else bad "интерфейс $NB_IFACE не найден или без IPv4"; fi
MTU=$(cat "/sys/class/net/$NB_IFACE/mtu" 2>/dev/null || echo "?")
echo "     MTU $NB_IFACE = $MTU (в подах будет на 50 меньше из-за vxlan)"

echo "Порты, которые займёт k3s"
PORTS="10250/tcp 8472/udp"
[[ "$ROLE" == "server" ]] && PORTS="6443/tcp $PORTS"
for p in $PORTS; do
  port="${p%/*}" proto="${p#*/}"
  flag=$([[ $proto == udp ]] && echo -u || echo -t)
  if ss -lnH "$flag" "sport = :$port" | grep -q .; then bad "$p уже занят: $(ss -lnpH "$flag" "sport = :$port" | head -1)"
  else ok "$p свободен"; fi
done
NP=$(ss -ltnH | awk '{print $4}' | sed 's/.*://' | awk '$1>=30000 && $1<=32767' | sort -un | tr '\n' ' ')
if [[ -n "$NP" ]]; then warn "в диапазоне NodePort 30000–32767 уже слушают порты: $NP — k3s может их перехватить"
else ok "диапазон NodePort 30000–32767 свободен"; fi

echo "Пересечения адресных пространств"
NETS=$( { ip -4 route | awk '{print $1}' | grep -E '^[0-9]+\.'; \
          command -v docker >/dev/null && docker network ls -q | xargs -r docker network inspect \
            -f '{{range .IPAM.Config}}{{.Subnet}} {{end}}' 2>/dev/null; } | tr ' ' '\n' | grep -E '^[0-9]' | sort -u)
python3 - "$CLUSTER_CIDR" "$SERVICE_CIDR" $NETS << 'PY'
import ipaddress, sys
cluster, service, *existing = sys.argv[1:]
ours = {"сеть подов": ipaddress.ip_network(cluster), "сеть сервисов": ipaddress.ip_network(service)}
failed = False
for name, net in ours.items():
    hit = False
    for e in existing:
        try: other = ipaddress.ip_network(e, strict=False)
        except ValueError: continue
        if other.prefixlen == 0: continue
        if net.overlaps(other):
            print(f"  \033[31mFAIL\033[0m {name} {net} пересекается с {other}"); hit = True
    if not hit: print(f"  \033[32mOK\033[0m   {name} {net} ни с чем не пересекается")
    failed = failed or hit
sys.exit(1 if failed else 0)
PY
[[ $? -ne 0 ]] && FAILED=1

if [[ "$ROLE" == "agent" ]]; then
  echo "GPU"
  if command -v nvidia-smi >/dev/null; then ok "драйвер: $(nvidia-smi --query-gpu=name,driver_version --format=csv,noheader | head -1)"
  else bad "nvidia-smi не найден"; fi
  if command -v nvidia-container-runtime >/dev/null; then ok "nvidia-container-toolkit установлен"
  else bad "nvidia-container-runtime не найден: поставь nvidia-container-toolkit"; fi
  echo "     Сейчас на GPU работают:"
  nvidia-smi --query-compute-apps=pid,process_name,used_memory --format=csv,noheader 2>/dev/null | sed 's/^/       /' || true
fi

echo
[[ $FAILED == 0 ]] && echo "Можно ставить." || echo "Есть проблемы — исправь до установки."
exit $FAILED
