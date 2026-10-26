# Задачи: AURA v2 на k3s

**Вход:** [spec.md](spec.md), [plan.md](plan.md), [research.md](research.md), [data-model.md](data-model.md), [contracts/](contracts/)

Обозначения: `[P]` — можно делать параллельно с соседними задачами (разные файлы, нет зависимостей); `[US1]`…`[US5]` — пользовательская история из спецификации. Тесты к чистым функциям пишутся вместе с ними или до них.

## Фаза 0. Проверка допущений на стенде

Блокирует всё: если допущение не подтвердится, меняется план.

- [x] **T000** Манифесты и инструкция для проверок T001–T004 на стенде: `deploy/spikes/`.
- [x] **T001** Проверить выдачу карты через аннотацию: под с `runtimeClassName: nvidia`, аннотацией `aura.dev/gpu-uuid` и `NVIDIA_VISIBLE_DEVICES` из Downward API, без `nvidia.com/gpu`; `nvidia-smi` в контейнере показывает ровно эту карту. Device plugin на ноде удалён.
- [x] **T002** Проверить сессию Isaac Sim с таким способом выдачи карты: стрим открывается, `NVIDIA_DRIVER_CAPABILITIES=all` даёт рендер и кодирование видео; две сессии на одной карте работают с общим кэшем шейдеров (закрывает второй вопрос «Требует уточнения» в спецификации).
- [x] **T003** Проверить права на каталоги `/var/lib/aura/kit-cache` и `/var/lib/aura/cache/assets` для пользователя образа Isaac Sim (при необходимости — `fsGroup` или подготовка каталогов при установке ноды).
- [x] **T004** Выбрать и проверить образ Isaac Lab 2.x, совместимый с Isaac Sim 5.1, и его точку входа; зафиксировать в `ISAAC_LAB_IMAGE` (закрывает «Требует уточнения» в спецификации).

**Контрольная точка:** допущения плана подтверждены или план обновлён. Результаты — в [research.md](research.md).

## Фаза 1. Основа

- [x] **T010** Скелет Go-модуля `aura-mngr` в каталоге `aura-mngr/` по структуре из `plan.md`. Код v1 в корне репозитория не меняется.
- [x] **T011** [P] `internal/config`: переменные из `plan.md`, тесты.
- [x] **T012** [P] Общий `pgxpool` в `main`, миграции таблиц `gpus`, `snapshots`, `jobs`, `events` (`users` из v1 без изменений).
- [x] **T013** [P] `internal/k8s`: клиент (in-cluster и kubeconfig для разработки), informers подов (`app.kubernetes.io/managed-by=aura`) и нод (`aura.dev/gpu=true`).
- [x] **T014** [P] `internal/storage/s3`: put, get, head, list, presign PUT/GET; тесты на минимальном S3 (например, контейнер SeaweedFS в тестах интеграции).
- [x] **T015** [P] `deploy/k8s`: namespace, runtimeclass, rbac, postgres, seaweedfs (+ Job создания бакетов), secrets.example, kustomization.
- [x] **T016** `Dockerfile` менеджера и минимальный `manager.yaml` (Deployment на служебной ноде, Service `NodePort` 30080), чтобы менеджер работал в кластере начиная с этой фазы.

**Контрольная точка:** менеджер стартует в кластере, подключается к PostgreSQL и S3, видит ноды. Пройдена 2026-10-26 на `etu-pc-3`; API и S3 доступны с машин пользователей по NodePort.

## Фаза 2. Карты и размещение [US2, US5]

- [x] **T020** [P] `pkg/placement`: типы `GPU`, `Workload`, `Request`; интерфейс стратегии; `least-loaded` (слоты → память → индекс); табличные тесты.
- [x] **T021** [P] `internal/gpu/discovery`: построение пода обнаружения (чистая функция, `podspec.DiscoveryPod`), разбор вывода `nvidia-smi` (тесты), запись в `gpus`, пометка `missing`.
- [x] **T022** `internal/gpu/allocator`: состояние карт = учёт + поды из informer + резервы; режимы размещения (FR-026); мьютекс; резервы с TTL; снятие резерва по появлению пода. Тест на гонку: 20 параллельных `Reserve` при K слотах → ровно K успехов (SC-003).
- [x] **T025** HTTP-слой из v1: сервер на chi, `/healthz`, JWT-аутентификация, роли и проверка окружения, `/auth/*`, репозиторий `users` на общем пуле; ошибки — `{"error": ...}` по `contracts/api.md`. Нужен для T023 и T024.
- [ ] **T023** Обнаружение при старте, при появлении ноды и по `POST /nodes/{node}/discover`.
- [ ] **T024** `GET /nodes` с картами и занятостью.

**Контрольная точка:** учёт карт совпадает с `nvidia-smi` на нодах; размещение работает на уровне карт.

## Фаза 3. Инстансы [US1]

- [ ] **T030** [P] `internal/k8s/podspec.SessionPod`: под по `contracts/workloads.md`; тесты на метки, аннотации, Downward API, `restartPolicy`, тома для режимов кэша, аргументы снапшота и корня ассетов, probes; под без карты не строится.
- [ ] **T031** [P] Вычисление статуса инстанса из пода (чистая функция): `creating`, `fetching`, `starting`, `ready`, `restarting`, `stopped`, `failed`; `StartError` (неверный UUID карты) → `failed` с причиной; тесты.
- [ ] **T032** `service/instance`: create (синхронный `id` + фон), list, get, delete, restart поверх k8s и allocator; события в `events`.
- [ ] **T033** Прокси `scene/load`, `scene/reset`, `script/exec`, `stream/reset` по IP пода; логи из `pods/log`; `health`.
- [ ] **T034** [P] `scripts/scene_server.py`: эндпоинты `/stream/status` и `/stream/reset` из прототипа + тесты на заглушках; ConfigMap генерируется kustomize.
- [ ] **T035** Хендлеры `/instances` по `contracts/api.md`, права и окружения как в v1.
- [ ] **T036** [P] `web/index.html`: адрес стрима — IP пода, выбор ноды и карты, кнопка сброса стрима.

**Контрольная точка:** сценарии истории 1 и SC-001 для инстансов проходят на стенде.

## Фаза 4. Ассеты и снапшоты [US3]

- [ ] **T040** [P] Скрипт `fetch` для init-контейнера (`chown` кэша шейдеров, ассеты под `flock`, снапшот) и его тест в контейнере rclone.
- [ ] **T041** `service/asset`: `GET /assets`, `POST /assets/uploads` (presigned PUT).
- [ ] **T042** `service/snapshot` поверх S3 и PostgreSQL: создание (экспорт → `config.json` и `rclone copy` через `pods/exec` в контейнер `sync`), список, получение, удаление; проверка совместимости из v1.
- [ ] **T043** Создание инстанса из снапшота на любой ноде (init `fetch` + `--/aura/snapshotId`).
- [ ] **T044** Разовый скрипт миграции снапшотов и пользователей из v1.
- [ ] **T045** Ассеты NVIDIA в S3 (FR-046): скрипт копирования выбранных префиксов `Assets/Isaac/5.1` в `assets/nvidia/isaac/5.1/` с машины с доступом к облаку NVIDIA; проверка на стенде, что сессия и обучение Cartpole берут ассеты из кэша ноды, включая способ передать корень ассетов коду обучения.

**Контрольная точка:** SC-004 — снапшот с одной ноды открывается на другой.

## Фаза 5. Обучение [US4]

- [ ] **T050** [P] `podspec.TrainingJob` по `contracts/workloads.md`; `scripts/python` (exec-обёртка); тесты.
- [ ] **T051** [P] Вычисление статуса обучения из Job и пода, включая код 75 и `OOMKilled`; тесты.
- [ ] **T052** `GET /code/{sha256}`; приём архива в `POST /jobs` (multipart, лимит 100 МБ, sha256, пропуск загрузки при наличии).
- [ ] **T053** `service/job`: create, list, get, logs (`follow`), stop (удаление пода с grace), delete; запись в `jobs` и фиксация кода выхода.
- [ ] **T054** `GET /jobs/{id}/files` — presigned-ссылки на `runs/<id>/`.
- [ ] **T055** `resume_from`: скачивание выхода прошлого запуска в `/resume`.

**Контрольная точка:** сценарии истории 4 проходят на стенде, в том числе остановка с `checkpointed` и продолжение на другой ноде.

## Фаза 6. Развёртывание и документация [US5]

- [ ] **T060** [P] `deploy/k3s`: скрипты прототипа (`preflight`, `install-server`, `install-agent`) с меткой `aura.dev/gpu=true` и подготовкой каталогов `/var/lib/aura`.
- [ ] **T061** [P] `manager.yaml`: probes и ресурсы (Deployment и Service — из T016); при старте менеджер ждёт PostgreSQL и S3 с повторами, а не завершается.
- [ ] **T062** README и `API_Reference.md` в настоящем времени; раздел про NetBird Network и другие VPN.
- [ ] **T063** Прогон `quickstart.md` на чистом кластере.

**Контрольная точка:** SC-005 и SC-006 — перезапуск менеджера без потерь, новая GPU-нода без правок конфигурации.

## Зависимости

Фаза 0 → Фаза 1 → Фаза 2 → (Фаза 3 ‖ Фаза 4 после T032) → Фаза 5 → Фаза 6. Задачи с `[P]` внутри фазы независимы.
