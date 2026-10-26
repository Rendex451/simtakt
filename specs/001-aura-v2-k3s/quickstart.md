# Quickstart: развёртывание и приёмка AURA v2

Этот документ — сценарий приёмки на стенде: если все шаги проходят, итерация готова.

## 1. Кластер

1. На каждой машине: `deploy/k3s/preflight.sh server|agent`.
2. Служебная нода: `deploy/k3s/install-server.sh`; GPU-ноды: `K3S_TOKEN=... deploy/k3s/install-agent.sh`.
3. `kubectl get nodes -L aura.dev/gpu` — все ноды `Ready`, у GPU-нод `true`.
4. На GPU-нодах **не** установлен NVIDIA device plugin.

## 2. Образы

На каждую GPU-ноду: `docker save <образ> | sudo k3s ctr images import -` для Isaac Sim 5.1, Isaac Lab 2.x и rclone; на служебную — для образов SeaweedFS и PostgreSQL, если `docker.io` недоступен из k3s.

## 3. NetBird

Одна Network на `10.142.0.0/16`, маршрутизатор — группа `aura-k3s-nodes`, политика `aura-users → aura-sessions`, протокол All. У пользователей с другими VPN — исключение `10.142.0.0/16` из их туннеля.

В `aura-k3s-nodes` входят все ноды кластера, включая сервер k3s, и только они. NodePort-ы менеджера (30080) и S3 (30333) на служебной ноде переправляют соединение в под, то есть пересылают его из `wt0` в сеть подов, а NetBird разрешает такую пересылку только маршрутизаторам сети `10.142.0.0/16`. Без служебной ноды в группе API и presigned-ссылки на ней недоступны, хотя порт 6443 отвечает.

## 4. AURA

```bash
cp deploy/k8s/secrets.example.yaml deploy/k8s/secrets.yaml   # заполнить
kubectl apply -k deploy/k8s
kubectl -n aura get pods                                      # manager, postgres, seaweedfs — Running
```

## 5. Приёмка

| # | Проверка | Ожидание |
| --- | --- | --- |
| 1 | `GET /nodes` | Все карты GPU-нод с UUID и памятью, совпадает с `nvidia-smi` |
| 2 | `POST /instances` без ноды и карты | `201` с `id` сразу; через время старта — `ready` и `stream_address` |
| 3 | Стрим по `stream_address` | Картинка и управление; повторное подключение проходит, при «No offer» помогает `stream/reset` |
| 4 | На ноде с двумя картами — два инстанса без указания карты | Разные карты |
| 5 | Инстанс с `node_id` + `gpu_id` заполненной карты | `409` |
| 6 | 20 параллельных `POST /instances` при K свободных слотах | Ровно K успешных |
| 7 | Загрузка ассета через `POST /assets/uploads`, инстанс с этим ассетом | Файлы в `/data/assets/<префикс>` |
| 8 | Снапшот на ноде A, инстанс из снапшота на ноде B | Сцена открывается |
| 9 | `POST /jobs` с архивом, `GET /jobs/{id}/files` | `succeeded`, чекпоинты скачиваются |
| 10 | `POST /jobs/{id}/stop` во время обучения, затем `resume_from` на другой ноде | `checkpointed`, обучение продолжается |
| 11 | Перезапуск пода менеджера | Инстансы и обучения на месте, занятость карт совпадает |
| 12 | Подключение новой GPU-ноды | Её карты появляются в `GET /nodes` и принимают нагрузку |
