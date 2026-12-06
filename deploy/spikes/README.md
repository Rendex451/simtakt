# Спайки

Проверки допущений плана на стенде (задачи T001–T004 и T045 в `specs/001-simtakt-k3s/tasks.md`).
T001–T004 создают всё в namespace `aura-spike` и на ноде — в каталогах `/var/lib/aura/kit-cache/spike-*`,
`/var/lib/aura/cache/assets/spike-d` и `/var/lib/aura/kit-cache/<gpu-uuid>/session`.

Порядок: T001 → T003 → T002 → T004. T002 использует способ выдачи прав из T003.

| Файл | Что проверяет |
| --- | --- |
| `t001-gpu.yaml`, `t001-second-gpu.yaml` | Карта из аннотации через Downward API, без device plugin |
| `t001-discovery.yaml` | Под обнаружения карт и формат вывода `nvidia-smi` |
| `t003-permissions.yaml`, `t003-node-prep.sh` | Права пользователя образа Isaac Sim на каталоги `/var/lib/aura` |
| `t002-session.yaml` | Сессия Isaac Sim со стримом по IP пода |
| `t004-isaac-lab.yaml`, `t004-train-job.yaml` | Образ Isaac Lab: версии, точка входа, SIGTERM → код 75, обучение как Job |
| `t045-train-job.yaml` | Обучение Cartpole с ассетами NVIDIA из кэша ноды (namespace `aura`, нужен развёрнутый SimTakt) |
| `render.sh` | Подставляет параметры стенда в манифест |
| `collect.sh` | Собирает статусы, коды выхода, события и логи всех подов в один файл |

## Подготовка

На машине с `kubectl` (например, `etu-pc-3`), из каталога `simtakt/deploy/spikes`:

```bash
export NODE=etu-pc-6                       # GPU-нода
export GPU_UUID=GPU-...                    # первая карта: sudo nvidia-smi -L на ноде
export GPU2_UUID=GPU-...                   # вторая карта, если на ноде их две
export ISAAC_LAB_IMAGE=nvcr.io/nvidia/isaac-lab:2.3.2
kubectl apply -f namespace.yaml
```

`render.sh` по умолчанию берёт `ISAAC_SIM_IMAGE=nvcr.io/nvidia/isaac-sim:5.1.0` и `AURA_UID=1234`.
`envsubst` — из пакета `gettext-base`.

Состояние ноды до проверок — пришлите вывод:

```bash
kubectl get ds -A | grep -i nvidia                                   # пусто: device plugin нет
kubectl get node $NODE -o jsonpath='{.status.allocatable}'; echo     # нет nvidia.com/gpu
kubectl get runtimeclass
# на GPU-ноде:
nvidia-smi --query-gpu=index,uuid,name,driver_version --format=csv   # драйвер ≥ 570.169 (MIN_DRIVER_VERSION образов)
nvidia-ctk --version
grep -vE '^\s*(#|$)' /etc/nvidia-container-runtime/config.toml
sudo grep -n -A4 nvidia /var/lib/rancher/k3s/agent/etc/containerd/config.toml
```

Прототип (`reference/prototype`) ставит NVIDIA device plugin и держит сессии в `aura-proto`.
До T001 уберите и то и другое — device plugin занимает карты в учёте kubelet, а сессии
прототипа — память GPU:

```bash
kubectl delete namespace aura-proto --ignore-not-found
helm -n nvidia-device-plugin uninstall nvdp
kubectl delete namespace nvidia-device-plugin --ignore-not-found
kubectl label nodes -l aura.dev/gpu=true nvidia.com/gpu.present-
```

## T001. Карта через аннотацию

```bash
./render.sh t001-gpu.yaml | kubectl apply -f -
./render.sh t001-second-gpu.yaml | kubectl apply -f -     # только на ноде с двумя картами
./render.sh t001-discovery.yaml | kubectl apply -f -
kubectl -n aura-spike get pods -o wide
```

| Под | Ожидание |
| --- | --- |
| `t001-annotated` | `NVIDIA_VISIBLE_DEVICES=[<GPU_UUID>]`, `nvidia-smi -L` — ровно эта карта, в `/dev` один `nvidiaN` |
| `t001-annotated-2` | То же со второй картой; два пода на одной ноде видят разные карты |
| `t001-no-annotation` | Фиксируем, что даёт пустое значение: ни одной карты, ошибка или все карты |
| `t001-bad-uuid` | Фиксируем отказ: причина в статусе пода (`CreateContainerError`, `RunContainerError` и текст) |
| `t001-image-default` | Фиксируем, что даёт `NVIDIA_VISIBLE_DEVICES=all` из образа без переменной в поде |
| `aura-gpu-discovery-<node>` | `Completed`, в логе строки `index, uuid, name, memory` по каждой карте |

## T003. Права на `/var/lib/aura`

Образ Isaac Sim работает не от root, а `fsGroup` на `hostPath` не действует. Сначала скопируйте
`t003-node-prep.sh` на GPU-ноду и запустите там:

```bash
scp t003-node-prep.sh $NODE: && ssh -t $NODE sudo AURA_UID=1234 ./t003-node-prep.sh
```

UID пользователя образа печатает `id` в логе `t003-a`; если он не 1234, повторите с правильным
`AURA_UID` (и экспортируйте его перед `render.sh`).

```bash
./render.sh t003-permissions.yaml | kubectl apply -f -
```

| Под | Способ | Ожидание |
| --- | --- | --- |
| `t003-a` | Каталог создаёт kubelet | Вероятно `WRITE FAIL`: каталог `root`, `0755` |
| `t003-b` | Каталог создан на ноде заранее | `WRITE OK` |
| `t003-c` | Kubelet создаёт, init от root делает `chown` | `WRITE OK` |
| `t003-d` | Кэш ассетов: init от root пишет, основной читает `readOnly` | `READ OK`, `RO OK` |
| `t003-e` | Общий кэш шейдеров с обучением от root | `MODIFY …`, `CREATE …` — фиксируем |

На ноде дополнительно: `sudo ls -lnR /var/lib/aura`.

## T002. Сессия Isaac Sim со стримом

`scene_server.py` берётся из `scripts/` (в нём есть `/stream/status`, `/stream/reset` и проверки сцены под `/aura/`):

```bash
kubectl -n aura-spike create configmap aura-scene-server \
  --from-file=scene_server.py=../../scripts/scene_server.py
SESSION=a ./render.sh t002-session.yaml | kubectl apply -f -
kubectl -n aura-spike get pod t002-session-a -o wide -w          # ждать READY 1/1, запомнить IP
```

Проверки:

1. Под `Ready` — значит, `scene_server` отвечает 200 на `/aura/ready`, сцена загружена. Ответ встроенного `/health` Kit этого не подтверждает.
2. `kubectl -n aura-spike exec t002-session-a -- nvidia-smi -L` — ровно карта `GPU_UUID`.
3. С машины с доступом к IP пода: Isaac Sim WebRTC Streaming Client на IP пода — видна картинка, работает
   управление. Отключиться и подключиться снова — записать, проходит ли повторное подключение.
   Если клиент получает «No offer is received from remote»: с той же машины
   `curl -X POST http://<IP пода>:8111/stream/reset` и подключиться ещё раз — записать, помогло ли.
4. Пока стрим открыт, на ноде:
   `nvidia-smi --query-gpu=index,encoder.stats.sessionCount,encoder.stats.averageFps --format=csv` —
   на карте `GPU_UUID` есть сессия кодировщика.
5. `kubectl -n aura-spike logs t002-session-a | grep -iE 'nvenc|encoder|livestream|error' | tail -50`.

Дополнительно — эти проверки подтверждают решения плана, которые иначе проверяются только в фазе 3:

6. **Падение Isaac Sim → перезапуск в том же поде.** На ноде:
   ```bash
   POD=$(sudo k3s crictl pods --name t002-session-a -q)
   CID=$(sudo k3s crictl ps --pod "$POD" --name isaac-sim -q)
   sudo kill -9 "$(sudo k3s crictl inspect -o go-template --template '{{.info.pid}}' "$CID")"
   ```
   Ожидание: `RESTARTS` 1, IP пода тот же, стрим снова подключается (записать, сразу или нет).
7. **Пользователь закрыл Isaac Sim.** В стриме: File → Exit. Ожидание: контейнер завершился с кодом 0,
   под `Completed`, перезапуска нет.
8. **Вторая сессия на той же карте с общим кэшем шейдеров** (вопрос «Требует уточнения» в
   спецификации). Сначала удалите или пересоздайте `t002-session-a`, затем запустите обе:
   ```bash
   SESSION=a ./render.sh t002-session.yaml | kubectl apply -f -
   SESSION=b ./render.sh t002-session.yaml | kubectl apply -f -
   ```
   Ожидание: обе `Ready`, обе стримят. Записать время до `Ready` каждой и ошибки в логах:
   `kubectl -n aura-spike logs t002-session-b | grep -iE 'cache|lock|corrupt|error' | tail -50`.
   Размер кэша: `sudo du -sh /var/lib/aura/kit-cache/$GPU_UUID/session` на ноде.

## T004. Образ Isaac Lab

Кандидаты — образы NVIDIA NGC линии Isaac Lab 2.3, единственной линии 2.x на Isaac Sim 5.1
(`OMNI_SERVER` в образах указывает на ассеты `Isaac/5.1`):

| Образ | Дата сборки | Примечание |
| --- | --- | --- |
| `nvcr.io/nvidia/isaac-lab:2.3.2` | 2026-01-29 | Основной кандидат, последний 2.x |
| `nvcr.io/nvidia/isaac-lab:2.3.1` | 2025-12-03 | Запасной |
| `nvcr.io/nvidia/isaac-lab:2.3.0` | 2025-10-23 | Запасной |

У всех трёх: пользователь `root`, `ENTRYPOINT ["/isaac-sim/runheadless.sh"]` (поэтому `command`
в поде обязателен), рабочий каталог `/workspace/isaaclab`, ~8 ГБ в сжатом виде. Линия 3.0 — уже не 2.x.

Загрузка на GPU-ноду:

```bash
docker pull nvcr.io/nvidia/isaac-lab:2.3.2
docker save nvcr.io/nvidia/isaac-lab:2.3.2 | sudo k3s ctr images import -
```

Проверки:

```bash
./render.sh t004-isaac-lab.yaml | kubectl apply -f -
kubectl -n aura-spike logs t004-inspect
```

1. `t004-inspect`: Isaac Sim `5.1.x`, версии `isaaclab*` и `rsl-rl`, есть ли `python` в `PATH`,
   `nvidia-smi -L` — карта из аннотации.
2. Точка входа: когда все три `t004-sig-*` в `Running`, пошлите SIGTERM каждому:
   ```bash
   for p in t004-sig-lab t004-sig-python t004-sig-exec; do kubectl -n aura-spike exec $p -- kill -TERM 1; done
   ```
   Через минуту — `./collect.sh`. Подходящая точка входа — та, где под завершился с кодом 75 и в
   логе есть `SIGTERM received`. Под, оставшийся в `Running`, значит, что PID 1 — shell, который
   не передал сигнал Python; при остановке обучения kubelet убьёт такой контейнер SIGKILL (код 137).
   Такие поды удалите: `kubectl -n aura-spike delete pod <имя> --grace-period=0`.
3. Обучение:
   ```bash
   ./render.sh t004-train-job.yaml | kubectl apply -f -
   kubectl -n aura-spike logs -f job/t004-train
   ```
   Ожидание: Job `Complete`, в логе итерации rsl_rl до 20. Записать время от старта пода до первой
   итерации и общее время.

Если `2.3.2` не проходит — повторите T004 с `ISAAC_LAB_IMAGE=nvcr.io/nvidia/isaac-lab:2.3.1`.

## T045. Ассеты NVIDIA из кэша ноды

Нужен развёрнутый SimTakt (`deploy/k8s`) и образы Isaac Sim, Isaac Lab и rclone на GPU-ноде.

1. **Копирование ассетов.** С машины, где открывается облако NVIDIA (ноутбук), в S3 SimTakt.
   Ключи — из `deploy/k8s/secrets.yaml` (`RCLONE_CONFIG_S3_ACCESS_KEY_ID`/`SECRET_ACCESS_KEY`):
   ```bash
   cd simtakt
   S3_ENDPOINT=http://s3.example.org:30333 S3_ACCESS_KEY=aura S3_SECRET_KEY=<ключ> ./deploy/nvidia-assets.sh
   ```
   Без аргументов копируются префиксы Cartpole: `Isaac/IsaacLab/Robots/Classic/Cartpole/` (61 КБ) и
   `Isaac/Environments/Grid/` (3,5 МБ). Ожидание: для каждого префикса два одинаковых `Total size` —
   в облаке NVIDIA и в S3 SimTakt.

   Для загрузки через прокси `HTTP_PROXY`/`HTTPS_PROXY` и `NO_PROXY` передаются
   в контейнер rclone, также поддерживается нижний регистр. Например,
   `HTTPS_PROXY=socks5://127.0.0.1:1080`; локальный прокси доступен благодаря
   `--network host` на Linux. Если к S3 нужен прямой доступ, добавьте его хост в
   `NO_PROXY`, например `NO_PROXY=localhost,127.0.0.1,s3.example.org`.
2. **Сессия.** В UI создать инстанс с ассетами `nvidia/isaac/5.1/Isaac/IsaacLab/Robots/Classic/Cartpole/`,
   дождаться `ready` и загрузить сцену:
   ```bash
   curl -s -H "$H" -X POST $API/instances/$ID/scene/load \
     -d '{"scene_path":"/data/assets/nvidia/isaac/5.1/Isaac/IsaacLab/Robots/Classic/Cartpole/cartpole.usd"}'
   ```
   Ожидание: `{"status":"ok",...}`, в стриме — тележка с шестом. В Content-браузере Isaac Sim
   (вкладка Isaac Sim) — дерево `/data/assets/nvidia/isaac/5.1/Isaac`.
3. **Обучение.**
   ```bash
   cd deploy/spikes
   NODE=etu-pc-6 GPU_UUID=GPU-83138fc1-d198-e128-24e2-80d06cbf0749 ./render.sh t045-train-job.yaml | kubectl apply -f -
   kubectl -n aura logs -f job/t045-train -c fetch
   kubectl -n aura logs -f job/t045-train -c train
   ```
   Ожидание: Job `Complete`, итерации rsl_rl до 20, в логе нет обращений к облаку:
   `kubectl -n aura logs job/t045-train -c train | grep -c omniverse-content-production` — `0`.
   Если обучение падает с `Could not open asset` или `Crate file missing TOKENS section`, а путь в ошибке
   начинается с `https://omniverse-content-production…` — `--kit_args` не дошёл до Isaac Lab; пришлите
   лог и вывод
   `kubectl -n aura logs job/t045-train -c train | grep -iE 'asset_root|nucleus|kit_args' | head -30`.
   Если путь локальный (`/data/assets/...`) — не хватает префикса: скопируйте его п. 1 с аргументом
   (относительно `Assets/Isaac/5.1/`) и добавьте в `fetch` манифеста.
4. Уборка: `kubectl -n aura delete job t045-train`.

## Что прислать

```bash
./collect.sh > results-$(date +%F).txt
```

Файл `results-*.txt`, вывод из раздела «Подготовка», `sudo ls -lnR /var/lib/aura` с ноды и по T002 —
что видно в стриме (п. 3–8), с временем до `Ready`.

## Уборка

```bash
kubectl delete namespace aura-spike
# на GPU-ноде:
sudo rm -rf /var/lib/aura/kit-cache/spike-* /var/lib/aura/cache/assets/spike-d /var/lib/aura/cache/assets/.lock-spike-d
```

Кэш шейдеров `/var/lib/aura/kit-cache/<gpu-uuid>/session` можно оставить: это тот же каталог, что использует SimTakt.
