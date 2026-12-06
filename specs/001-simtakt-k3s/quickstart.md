# Quickstart: развёртывание и приёмка SimTakt

Этот документ — сценарий приёмки на стенде: если все шаги проходят, итерация готова.

## 1. Кластер

1. Для новой установки указать в `reference/prototype/config.env` доступный нодам `K3S_SERVER_HOST` и при необходимости диапазоны подов и сервисов. На машинах с несколькими интерфейсами можно задать `NODE_IP` и `FLANNEL_IFACE` при запуске скриптов.
2. Выполнить `reference/prototype/00-k3s/preflight.sh` с аргументом `server` на служебной ноде и `agent` на GPU-нодах. Затем запустить `reference/prototype/00-k3s/install-server.sh` на служебной ноде и `K3S_TOKEN=... reference/prototype/00-k3s/install-agent.sh` на GPU-нодах.
3. `kubectl get nodes -L aura.dev/gpu` — все ноды `Ready`, у GPU-нод `true`.
4. На GPU-нодах **не** установлен NVIDIA device plugin.

## 2. Образы

На каждую GPU-ноду: `docker save <образ> | sudo k3s ctr images import -` для Isaac Sim 5.1, Isaac Lab 2.x и rclone; на служебную — для образов SeaweedFS и PostgreSQL, если `docker.io` недоступен из k3s.

## 3. Сетевой доступ

- Пользователь открывает API и GUI по доступному адресу менеджера. Манифест публикует сервис через NodePort `30080`.
- Нативному клиенту Isaac Sim нужны TCP `49100` и UDP `47998` по `stream_address` сессии. В текущей конфигурации это IP пода.
- Для открытия presigned-ссылок клиенту нужен доступ к URL S3 из `S3_PUBLIC_ENDPOINT`. Манифест публикует шлюз через NodePort `30333`. Загрузка ассетов из GUI использует адрес менеджера.

## 4. SimTakt

На служебной ноде из корня репозитория:

```bash
docker build -t simtakt-manager:dev .
docker save simtakt-manager:dev | sudo k3s ctr images import -
test -f deploy/k8s/secrets.yaml || cp deploy/k8s/secrets.example.yaml deploy/k8s/secrets.yaml
```

Заполнить `deploy/k8s/secrets.yaml`. Для presigned-ссылок указать `S3_PUBLIC_ENDPOINT`
в Secret `aura-s3` перед применением манифестов, в том числе при обновлении установки.
При пустом значении ссылки используют адрес `S3_ENDPOINT` менеджера.

```bash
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

### Проверки корректности инстансов и снапшотов

Проверки выполняются на новых тестовых инстансах. Образ менеджера и ConfigMap
`aura-scene-server` соответствуют текущему коду; запущенный Isaac Sim не перечитывает
Python-модуль при обновлении ConfigMap. Перезапуск через API сохраняет PodSpec,
поэтому для проверки новых probes и скрипта `fetch` инстанс удаляется и создаётся заново.

- Загрузить несуществующую или некорректную USD-сцену: `/scene/load` возвращает
  `status=error` с причиной, а не `ok`. Проверить также `/scene/reset`.
- При восстановлении снапшота `/aura/ready` пода отвечает 503 до окончания загрузки,
  затем 200; `/aura/health` доступен для диагностики всё время. Ошибка восстановления
  оставляет `/aura/ready` в 503, причина видна в `/aura/health` и логах `isaac-sim`.
  Оба маршрута возвращают JSON-объект состояния сцены, не строку `"OK"` встроенного
  health-обработчика Kit.
- Сделать снапшот с ассетами на ноде A, создать из него инстанс на ноде B с пустым
  кэшем, проверить геометрию и материалы в стриме. `ready` без проверки сцены не
  заменяет SC-004.
- На специально созданном тестовом снапшоте удалить `scene.usd` из S3, оставив
  `has_scene=true`: создание инстанса возвращает 404 и не занимает слот. Пустой
  обязательный файл даёт 409. Config-only снапшот открывается без `scene.usd`.
- Сразу после `POST /instances` отправить `DELETE`: после завершения операции
  инстанс и под отсутствуют, слот свободен. Повторить удаление во время restart.
- Запустить на одной ноде инстансы с префиксами `robot/` и `robot/meshes/`:
  синхронизации используют общую блокировку, обе сессии получают целые файлы.
- Проверить запись, чтение и удаление файла порядка 1 МиБ в каждом бакете
  `assets`, `snapshots`, `code`, `runs`. Для SeaweedFS топология
  `http://127.0.0.1:9333/dir/status` показывает writable-тома соответствующих
  collection; доступность TCP-порта или HEAD бакета не подтверждает запись.

### Обучение: приёмка через API

Для загрузки `.py` с ноутбука в работающий Sim используется кнопка Python в
карточке готового инстанса. После обновления образа менеджера и ConfigMap
`aura-scene-server` процесс Sim перезапускается через Restart инстанса либо
создаётся новый тестовый инстанс. Обновление ConfigMap само по себе не перечитывает
загруженный Python-модуль. Выбрать файл UTF-8 до 1 МиБ и нажать Upload and run:
обычный скрипт завершает запуск, asyncio-задачи отражаются как running и затем
completed/failed. `print` непосредственного запуска и traceback видны в диалоге;
вывод последующих обработчиков сцены — в Instance logs. Обычный скрипт
`if __name__ == "__main__": print(__file__)` проверяет запуск файла без Script Editor.

На служебной ноде, из корня репозитория:

```bash
grep -F 'var FEATURES={snapshots:true,restore:true,jobs:true};' web/index.html
phase5_image="docker.io/library/simtakt-manager:phase5-$(date -u +%Y%m%d%H%M%S)"
docker build -t "$phase5_image" .
docker save "$phase5_image" | sudo k3s ctr images import -
sudo k3s kubectl apply -f deploy/k8s/rbac.yaml
sudo k3s kubectl apply -k scripts
sudo k3s kubectl -n aura set image deployment/aura-manager manager="$phase5_image"
sudo k3s kubectl -n aura rollout status deployment/aura-manager --timeout=180s
sudo k3s kubectl -n aura logs deployment/aura-manager --tail=100
```

Каждая сборка получает отдельный тег, который указывается в Deployment. Образ
импортируется в containerd именно служебной ноды, где запускается менеджер.
UI встроен в бинарник менеджера; обновление ConfigMap меняет скрипты подов, но
не HTML интерфейса. `deploy/k8s/manager.yaml` использует `simtakt-manager:dev` для
начального развёртывания; повторное применение этого файла устанавливает этот тег.
Версию страницы проверяют по адресу UI, независимо от поля API URL на странице входа:

```bash
curl -fsS "$API/ui/" | grep -E 'var FEATURES|Code archive'
```

Ожидание: `jobs:true` и строка формы `Code archive`. Если страница отличается,
для диагностики нужны образ Deployment и фактический imageID пода:

```bash
sudo k3s kubectl -n aura get deployment aura-manager \
  -o jsonpath='{.spec.template.spec.containers[0].image}{"\n"}'
sudo k3s kubectl -n aura get pods -l app=aura-manager \
  -o jsonpath='{range .items[*]}{.metadata.name}{"\t"}{.status.containerStatuses[0].imageID}{"\n"}{end}'
```

На GPU-нодах импортированы Isaac Lab 2.3.2 и rclone 1.75.2. Манифесты
`deploy/k8s` включают миграцию `0004_job_lifecycle`, права patch на поды и
ConfigMap `aura-train-bin` с `python` и `train-upload`. Проверка использует
`examples/jobs/checkpoint/train.py`: настоящий SimulationApp, обработчик SIGTERM,
атомарная запись чекпоинта и продолжение счётчика; RL-обучение проверяется отдельно T045.
Рабочий каталог кода read-only, поэтому результаты обучения пишутся в `$AURA_OUTPUT_DIR`.
Код устанавливает обработчик SIGTERM после создания SimulationApp и завершается с 75
только после сохранения чекпоинта. Общий grace учитывает также финальную выгрузку.

Команды выполняются из корня репозитория; `API` — URL менеджера, `TOKEN` — JWT пользователя
с правом `dev`. `NODE_A` и `NODE_B` — две разные готовые GPU-ноды из `GET /nodes`.

```bash
WORK=$(mktemp -d)
tar -czf "$WORK/code.tar.gz" -C examples/jobs/checkpoint train.py
SHA=$(sha256sum "$WORK/code.tar.gz" | cut -d' ' -f1)
jq -n --arg node "$NODE_A" '{name:"checkpoint-check",node_id:$node,
  command:["python","train.py","--simulation-app","--seconds","600"],
  stop_grace_seconds:300}' > "$WORK/spec.json"
curl --fail-with-body -sS -H "Authorization: Bearer $TOKEN" \
  -F "spec=@$WORK/spec.json;type=application/json" -F "code=@$WORK/code.tar.gz" \
  "$API/jobs" > "$WORK/created.json"
ID=$(jq -r .id "$WORK/created.json")
jq . "$WORK/created.json"
curl --fail-with-body -sS -H "Authorization: Bearer $TOKEN" "$API/code/$SHA"
```

Ожидание: `201`, сразу известны ID, нода, карта и хэш; после `fetching` — `running`.
`GET /jobs/<id>/logs?tail=200` содержит `TRAIN_READY pid=1`. Для потокового просмотра:

```bash
curl --fail-with-body -sSN -H "Authorization: Bearer $TOKEN" \
  "$API/jobs/$ID/logs?tail=100&follow=true"
```

Перед stop дождаться `TRAIN_READY`, затем в другом терминале:

```bash
curl --fail-with-body -sS -H "Authorization: Bearer $TOKEN" -X POST "$API/jobs/$ID/stop"
curl --fail-with-body -sS -H "Authorization: Bearer $TOKEN" "$API/jobs/$ID"
curl --fail-with-body -sS -H "Authorization: Bearer $TOKEN" "$API/jobs/$ID/files" > "$WORK/files.json"
```

Ожидание после завершения: `status=checkpointed`, `exit_code=75`, `artifacts_status=ready`,
`can_delete=true`; в списке файлов есть `checkpoint.json`, `.aura/` отсутствует.
Скачать файл по presigned URL с пользовательской машины: `step > 0`, `exit_code=75`.
Пока `train` уже завершился, а upload ещё работает, `can_delete=false`; удаление даёт 409.

Продолжение без передачи архива, на другой ноде:

```bash
jq -n --arg node "$NODE_B" --arg sha "$SHA" --arg previous "$ID" \
  '{name:"resume-check",node_id:$node,code_sha256:$sha,resume_from:$previous,
    command:["python","train.py","--simulation-app","--seconds","60"],
    stop_grace_seconds:300}' > "$WORK/resume.json"
curl --fail-with-body -sS -H "Authorization: Bearer $TOKEN" \
  -F "spec=@$WORK/resume.json;type=application/json" "$API/jobs" > "$WORK/resumed.json"
RESUME_ID=$(jq -r .id "$WORK/resumed.json")
jq . "$WORK/resumed.json"
```

Ожидание: в логах нового ID — `RESUMED step=...`, итоговый счётчик больше исходного,
`succeeded`, `exit_code=0`, `artifacts_status=ready`. Нода — `NODE_B`.
Удалить ресурсы первого запуска через `DELETE /jobs/<id>`: ответ 202,
после очистки `resources_deleted=true`; история, файлы и resume доступны.

Дополнительные проверки на тестовых запусках:

- Перезапустить менеджер до появления пода, во время обучения и во время stop:
  слот не теряется, второй Job не появляется, остановка продолжается.
- Остановить сразу после `201`, повторить stop: GPU освобождается после прекращения
  нагрузки; при остановке до создания пода он не запускается.
- Указать отсутствующий код, неверный хэш, архив с `../` или ссылкой: 400/404,
  слот не занимается. Архив более 100 МиБ даёт 413.
- Сымитировать сбой финальной выгрузки: код train сохраняется независимо от upload,
  `artifacts_status=failed`, resume даёт 409. При временной недоступности S3 менеджер
  повторяет проверку и удерживает finalizer до сохранения исхода.
- Завершить train с кодом 1 и отдельный запуск через OOM: `failed`, точный код;
  у OOM — `oom_killed=true`. 137/143 без запроса stop не считаются `stopped`.
- На одной GPU запустить сессию и обучение: оба учитываются в `GET /nodes`, общий
  лимит слотов соблюдается. Пользователь с правом только `prod` не создаёт и
  не останавливает обучение; чужой stop/delete даёт 403, admin имеет доступ.

T045 подтверждает локальный корень NVIDIA-ассетов на настоящем Cartpole:
`deploy/spikes/README.md`, раздел T045. В пользовательском коде корень передаётся в
SimulationApp; стандартному `train.py` Isaac Lab — через `--kit_args` с настройками
`--/persistent/isaac/asset_root/default` и `--/persistent/isaac/asset_root/cloud`.

Для разбора результата сохранить ответы API и логи до удаления подов. На машине
пользователя (без токена и presigned URL в диагностическом файле):

```bash
for run in "$ID" "$RESUME_ID"; do
  curl --fail-with-body -sS -H "Authorization: Bearer $TOKEN" "$API/jobs/$run" > "$WORK/$run.json"
  curl -sS -H "Authorization: Bearer $TOKEN" "$API/jobs/$run/logs?tail=300" > "$WORK/$run-train.log"
  curl --fail-with-body -sS -H "Authorization: Bearer $TOKEN" "$API/jobs/$run/files" \
    | jq 'map(del(.url))' > "$WORK/$run-files.json"
done
```

На служебной ноде, подставив ID обоих запусков:

```bash
ID=<первый-id>
RESUME_ID=<второй-id>
k() { sudo k3s kubectl -n aura "$@"; }
k logs deployment/aura-manager --tail=500 > phase5-manager.log
for run in "$ID" "$RESUME_ID"; do
  k get pods -l "aura.dev/id=$run" -o json > "phase5-$run-pods.json"
  for container in fetch train upload; do
    k logs -l "aura.dev/id=$run" -c "$container" --tail=300 \
      > "phase5-$run-$container.log" 2>&1 || true
  done
done
```

## Фазы 6–8 — проекты, обучение и просмотр политики

### Обновление приложения на служебной ноде

Команды выполняются из корня репозитория.

```bash
BUILD_TAG="simtakt-$(date -u +%Y%m%d%H%M%S)"
docker build -t "simtakt-manager:${BUILD_TAG}" .
docker save "simtakt-manager:${BUILD_TAG}" | sudo k3s ctr images import -
kubectl apply -k deploy/k8s/
kubectl -n aura set image deployment/aura-manager "manager=simtakt-manager:${BUILD_TAG}"
kubectl -n aura rollout status deployment/aura-manager --timeout=180s
kubectl -n aura logs deployment/aura-manager --tail=100
```

Образ должен находиться в containerd служебной ноды, на которой запускается менеджер.
Миграция `0005_projects` применяется при старте менеджера. Операции просмотра создают
новые сессии с актуальным `scene_server.py` из ConfigMap.

Проверка доступности GUI проектов из пользовательской сети

```bash
SIMTAKT_URL=http://simtakt.example.org:30080
curl -fsS "${SIMTAKT_URL}/ui/" | grep -F workspace.js
```

### Приёмка через GUI

1. Войти с доступом к dev. В разделе «Сессии» нажать «Запустить Isaac Sim» и
   создать сессию с пустой сценой и автоматическим выбором GPU. Дождаться готовности,
   скопировать адрес и подключиться из Isaac Sim Streaming Client. Проверить
   доступность адреса сессии с машины клиента.
2. Сохранить снапшот из карточки сессии. В разделе «Снапшоты» нажать
   «Запустить сессию». Проверить выбранный снапшот и автоматическое размещение,
   затем запустить сессию и проверить восстановленную сцену в стриме.
   Освободить тестовые GPU-слоты, удалив созданные для этого шага сессии.
3. В «Проектах» указать имя `cartpole-check` и выбрать «Из шаблона Cartpole».
   Требуются два NVIDIA-префикса из `examples/jobs/cartpole/aura.yaml`.
   Проверить версию, SHA-256 кода и число закреплённых входных файлов.
4. В поле «Команда обучения» задать `--num_envs 128 --iterations 20` для
   короткого прогона, указать seed и сохранить новую версию. Для оценки качества
   политики использовать больше итераций. Кнопка «Выбрать ассеты» добавляет
   несколько префиксов в конфигурацию. Изменения применяются после сохранения версии.
5. Нажать «Запустить обучение» и выбрать автоматическое размещение либо ноду и GPU.
   На экране запуска открыть «Версия проекта», «Подготовка» и «Обучение».
   Проверить версию, seed, состояние и журналы контейнеров `fetch` и `train`.
   Обновить страницу на выбранном этапе и проверить, что открывается тот же этап.
6. Дождаться состояния «Доступны» на этапе «Артефакты». Через «Скачать файлы»
   проверить `model_final.pt`, `policy.json`, `policy-manifest.json` и при наличии
   `evaluation.json`. Нажать «Посмотреть в симуляторе», выбрать модель и новую сессию.
7. Дождаться состояния «Модель запущена». Скопировать адрес Streaming Client.
   Проверить управление Cartpole обученной политикой. Открыть карточку через
   «Открыть сессию», затем вернуться к запуску из карточки.
8. Для сессии, созданной из модели, проверить Stop and remove session.
   Для просмотра в существующей сессии подготовить сессию с теми же закреплёнными
   входами и разрешить замену сцены в форме. Кнопка Release playback operation
   завершает операцию просмотра, сохраняя выбранную сессию.
9. Нажать «Продолжить обучение» у запуска с доступным сохранением. Проверить
   ссылку «Исходный запуск», прежнюю версию кода и доступность нового сохранения.
10. В «Узлы и GPU» сверить UUID, слоты и связи с открытыми сессиями и задачами.
    В «Ассеты» указать разрешённый каталог назначения, добавить несколько папок
    с тестовыми файлами и нажать «Загрузить выбранное». Проверить, что каталог
    показывает обе папки с исходными вложенными путями. Для загрузки под `nvidia/`
    нужна учётная запись администратора.

### Сценарии отказов и восстановления

- Указать отсутствующий обязательный файл в Advanced configuration и сохранить версию.
  Проверить сообщение с путём файла и отсутствие нового обучения/GPU-резерва.
- Указать отсутствующий Python entrypoint. Проверить отказ публикации версии.
- Изменить рабочую конфигурацию и опубликовать новую версию. Проверить неизменность
  параметров прежнего запуска через Repeat / edit parameters и выбор прежней версии.
- Перезапустить менеджер во время подготовки сессии просмотра. Проверить восстановление
  операции и единственность созданной сессии.
- Перезапустить менеджер после running. Проверить сохранность истории просмотра.
- Проверить отказ просмотра для несовместимого формата политики или Isaac Sim.
- Проверить запрет изменения проекта и остановки просмотра другим разработчиком.

Если сетевой сбой прерывает передачу Python-скрипта и сервер не сохранил его run ID,
операция сообщает о прерывании. Пользователь проверяет логи, очищает созданную сессию
и создаёт новую операцию просмотра.

### Сбор диагностических данных

После входа можно использовать JWT из ответа `/auth/login`. Токен задаётся в `AURA_TOKEN`.

```bash
curl -fsS -H "Authorization: Bearer ${AURA_TOKEN}" "${SIMTAKT_URL}/diagnostics"
curl -fsS -H "Authorization: Bearer ${AURA_TOKEN}" "${SIMTAKT_URL}/projects"
curl -fsS -H "Authorization: Bearer ${AURA_TOKEN}" "${SIMTAKT_URL}/playbacks"
kubectl -n aura get pods -o wide
kubectl -n aura logs deployment/aura-manager --tail=200
```

Для проблемного job или инстанса сохранить ответы `/jobs/<id>`, `/jobs/<id>/progress`,
`/instances/<id>`, `/instances/<id>/progress` и логи контейнеров fetch и train/isaac-sim.
`/instances/<id>/info` возвращает версию Isaac Sim и хеш скрипта, загруженного процессом.

Образ в конфигурации может задаваться тегом либо immutable digest. Наблюдаемый image ID
сохраняется в истории обучения. Для повторов с фиксированным образом администратор
указывает образ с digest в конфигурации проекта.
