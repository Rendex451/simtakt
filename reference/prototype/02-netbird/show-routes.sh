#!/usr/bin/env bash
# Печатает, что настроить в NetBird: одна Network на всю сеть подов кластера,
# маршрутизатор — группа пиров нод кластера. Network на каждую ноду не создаётся.
set -euo pipefail
source "$(dirname "$0")/../config.env"

cat << TXT
NetBird → настройка один раз на весь кластер:

1. Groups
   • aura-k3s-nodes — пиры нод кластера (только те, где стоит k3s; список ниже)
   • aura-users     — пиры пользователей, которые смотрят стримы
   • aura-sessions  — группа ресурсов

2. Networks → Add Network "aura-pods"
   • Resource:     ${CLUSTER_CIDR}  (группа ресурсов aura-sessions)
   • Routing peer: группа aura-k3s-nodes, masquerade включён

3. Access Control → Add Policy
   • aura-users → aura-sessions, протокол All
     (без UDP сигнализация установится, а картинки не будет)

Ноды кластера, которые должны быть в группе aura-k3s-nodes:
TXT
kubectl get nodes -o jsonpath='{range .items[*]}  {.metadata.name}  ({.status.addresses[?(@.type=="InternalIP")].address}){"\n"}{end}'
cat << 'TXT'

В группе не должно быть машин без k3s: NetBird сам выбирает маршрутизатор из группы,
и машина без k3s отправит трафик к подам в никуда.

Новая GPU-нода = добавить её пир в aura-k3s-nodes (лучше автоматически, setup-ключом
с автоназначением группы). Больше в NetBird ничего не меняется.

Проверка с машины пользователя:
  netbird networks ls          # видна сеть подов
  ip route get <IP пода>        # маршрут через wt0, а не через другой VPN
TXT
