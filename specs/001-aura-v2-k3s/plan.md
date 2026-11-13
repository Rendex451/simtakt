# План реализации: AURA v2 на k3s

**Спецификация:** [spec.md](spec.md)

## Технический контекст

| | |
| --- | --- |
| Язык | Go 1.26 (как в v1), Python для `scene_server.py` (внутри Kit) |
| HTTP | chi (из v1) |
| Kubernetes | client-go: typed clientset, informers для подов, Job и нод, `pods/exec`, `pods/log` |
| S3 | `aws-sdk-go-v2` (только S3 API, без привязки к SeaweedFS) |
| БД | PostgreSQL, pgx (из v1); общий `pgxpool` создаётся в `main` |
| Синхронизация данных в подах | образ `rclone/rclone` |
| Кластер | k3s v1.36, нода-сервер `etu-pc-3`, GPU-ноды по метке `aura.dev/gpu=true` |
| Тесты | `go test`, `k8s.io/client-go/kubernetes/fake`, `pytest` для `scene_server` |

## Ключевые решения

| Решение | Почему | Отвергнутые варианты |
| --- | --- | --- |
| Карта выбирается менеджером и передаётся через аннотацию `aura.dev/gpu-uuid` → Downward API → `NVIDIA_VISIBLE_DEVICES` | Нода ≠ карта; device plugin сам выбирает карту на ноде и с time-slicing не распределяет слоты равномерно. Спецификация пода не изменится, когда выбор переедет в плагин kube-scheduler (`PreBind` пишет ту же аннотацию) | Device plugin + time-slicing; DRA (выдача GPU в драйвере NVIDIA — технологическое превью) |
| Источник правды о занятости карт — поды AURA, плюс резервы в памяти | Переживает перезапуск менеджера без отдельной таблицы, которая может разойтись с кластером | Таблица занятости в PostgreSQL |
| Голый Pod, `restartPolicy: OnFailure` | Перезапуск контейнера сохраняет IP пода и адрес стрима; выход пользователя (код 0) завершает инстанс | Deployment (меняет имя и IP пода при пересоздании) |
| Окружение — метка, не политика | Политика описывает природу нагрузки | dev/prod с разными `restartPolicy` |
| S3 + локальные кэши, которые ведёт AURA | Независимость от ноды, скорость локального диска, никаких ручных путей | Одинаковые `hostPath`; NFS (мелкие файлы USD медленно по сети, единая точка отказа) |
| Снапшот выгружает контейнер синхронизации через `pods/exec` | Не нужен свой HTTP-сервис в sidecar; права узкие | Выгрузка через менеджер (данные шли бы через него) |
| Нативные sidecar-контейнеры для выгрузки результатов обучения | Kubernetes сам завершает sidecar после основного контейнера, что даёт момент для финальной синхронизации | Обычный второй контейнер (Job не завершается, пока он жив) |
| Стратегия размещения в `pkg/placement` без зависимостей от Kubernetes | Её же потом использует плагин планировщика и симулятор | Логика прямо в сервисе инстансов |

## Структура проекта

v2 — отдельный Go-модуль `aura-mngr` в каталоге `aura-mngr/`; каталог готов к выносу в собственный репозиторий. Код v1 в корне репозитория служит справкой и не меняется. Пути ниже — относительно `aura-mngr/`.

```
cmd/
  manager/                 # точка входа (из v1)
internal/
  api/                     # хендлеры (из v1) + jobs, assets, gpus, stream
  config/
  logger/                  # slog (из v1)
  k8s/                     # клиент, informers, построители спецификаций подов и Job
    podspec/               # чистые функции: SessionPod(), TrainingJob() — без вызовов API
  gpu/                     # учёт карт: обнаружение, занятость, резервы
  service/
    auth/                  # пользователи, роли, окружения, JWT (из v1)
    instance/              # инстансы поверх k8s (вместо Docker)
    snapshot/              # снапшоты поверх S3 и PostgreSQL
    job/                   # обучение
    asset/                 # presigned-загрузки, список ассетов
  storage/s3/              # тонкая обёртка над aws-sdk-go-v2
  repository/              # pgx: users (из v1), gpus, snapshots, jobs, events
pkg/
  placement/               # стратегии размещения (интерфейс + least-loaded)
scripts/
  scene_server.py          # из прототипа: + /stream/status, /stream/reset
  python                   # exec-обёртка точки входа обучения (ConfigMap aura-train-bin)
  test_scene_server.py
Dockerfile                 # образ менеджера; собирается на ноде, импортируется в containerd k3s
web/
  index.html               # из v1, адрес стрима = IP пода; встроен в бинарник (web.go), отдаётся по /ui/
deploy/
  k3s/                     # скрипты установки из прототипа (preflight, server, agent)
  k8s/                     # kustomize: namespace, rbac, manager, postgres, seaweedfs, configmaps
```

## Компоненты и потоки

### Создание инстанса

1. Хендлер проверяет права, валидирует имя, `node_id`/`gpu_id`, `snapshot_id`, `assets`.
2. Генерируется `id` (8 hex, как в v1).
3. `gpu.Allocator.Reserve(req)` под мьютексом: собирает состояние карт (учёт + поды + резервы), применяет режим размещения и стратегию, создаёт резерв с TTL. Ошибки: `ErrNoCapacity` → 429, `ErrGPUFull`/`ErrNodeFull`/`ErrNodeNotReady` → 409, `ErrNodeNotFound`/`ErrGPUNotFound` → 404, `ErrGPUWithoutNode` → 400.
4. Ответ `201` с `id`, нодой и картой; дальше — в фоновой горутине.
5. `podspec.SessionPod(...)` строит под (см. `contracts/workloads.md`), создание через API.
6. Резерв снимается, когда informer видит под с этой аннотацией, или при ошибке создания; по TTL — страховка. Создание и перезапуск имеют операцию с сигналом завершения. Удаление ждёт её в фоне, проверяет под напрямую через API и освобождает резерв только после удаления. UID пода и события удаления informer защищают API от устаревших записей кэша.

### Состояние и статус

Informers подов (метка `app.kubernetes.io/managed-by=aura`) и нод держат кэш. Статус инстанса вычисляется из фазы пода, состояния контейнера и готовности. Учёт карт берёт занятость из этого же кэша: поды с аннотацией `aura.dev/gpu-uuid` не в фазах `Succeeded`/`Failed`, плюс резервы, у которых ещё нет пода с тем же `aura.dev/id`. В размещении участвуют активные карты готовых нод.

### Обнаружение карт

Для каждой ноды с `aura.dev/gpu=true` менеджер создаёт под `gpu-discovery-<node>` (`runtimeClassName: nvidia`, `NVIDIA_VISIBLE_DEVICES=all`, `restartPolicy: Never`, команда `nvidia-smi --query-gpu=index,uuid,name,memory.total --format=csv,noheader,nounits`), читает лог, записывает карты в таблицу `gpus`, удаляет под. Карта, пропавшая при повторном обнаружении, помечается `missing` и не участвует в размещении.

### Снапшот

1. `POST /instances/{id}/snapshot` → `scene_server` `/scene/export` в `/snapshots/<sid>/scene.usd` (общий `emptyDir` основного контейнера и контейнера синхронизации).
2. Менеджер выполняет в контейнере синхронизации через `pods/exec` `rclone move /snapshots/<sid> s3:snapshots/<sid>`: сцена уходит в S3 и не занимает `emptyDir` пода. `config.json` с версиями (как в v1) менеджер пишет в S3 сам — он маленький.
3. Метаданные — в таблицу `snapshots`.

### Обучение

`POST /jobs` (multipart) → sha256 архива → `code/<sha>.tar.gz` в S3, если нет → резерв карты → `podspec.TrainingJob(...)` → создание Job. Статус — из Job и его пода; код выхода 75 → `checkpointed`.

Архив хранится в бакете `code` под ключом `<sha>.tar.gz`; до загрузки проверяется tar.gz.
Строка `jobs` сохраняется до создания Kubernetes Job. Очередь согласования обрабатывает
события Job и подов и повторяет незавершённые операции. До открытия HTTP API из БД
восстанавливаются резервы Job, у которых ещё нет пода. Резерв такого Job не истекает
по TTL и снимается при появлении пода или подтверждённом прекращении запуска.
Остановка сохраняется в БД, удаляет Job с `Orphan` и затем под с grace. Выход `train`
сохраняется отдельно от состояния выгрузки. После завершения контейнеров и сохранения
исхода выгрузки менеджер снимает finalizer AURA. История остаётся после удаления ресурсов.

## Безопасность

- ServiceAccount менеджера: см. `contracts/workloads.md`, раздел RBAC.
- `NVIDIA_VISIBLE_DEVICES` в окружении — привилегия: любой под в кластере может указать себе карту. Допустимо, пока GPU-нагрузки создаёт только AURA; записано в допущениях спецификации.
- Учётные данные S3 — в Secret; поды получают только нужные бакеты (на этой итерации — общий ключ для init- и sidecar-контейнеров).
- Пароль PostgreSQL и секрет JWT — в Secret.

## Конфигурация менеджера (переменные окружения)

| Переменная | По умолчанию |
| --- | --- |
| `NAMESPACE` | `aura` |
| `KUBECONFIG` | пусто — ServiceAccount пода; путь к kubeconfig — для запуска вне кластера |
| `ISAAC_SIM_IMAGE` | `nvcr.io/nvidia/isaac-sim:5.1.0` |
| `ISAAC_SIM_VERSION` | `5.1.0` — версия Isaac Sim для проверки совместимости снапшотов (`X.Y` или `X.Y.Z`); меняется вместе с `ISAAC_SIM_IMAGE` |
| `ISAAC_LAB_IMAGE` | `nvcr.io/nvidia/isaac-lab:2.3.2` |
| `RCLONE_IMAGE` | `rclone/rclone:1.75.2` |
| `ISAAC_SIM_UID` | `1234` (пользователь `isaac-sim` образа Isaac Sim) |
| `GPU_SLOTS` | `4` |
| `PLACEMENT_STRATEGY` | `least-loaded` |
| `KIT_CACHE_MODE` | `per-gpu` (`per-instance` — запасной) |
| `S3_ENDPOINT`, `S3_ACCESS_KEY`, `S3_SECRET_KEY` | из Secret |
| `S3_PUBLIC_ENDPOINT` | адрес S3 для пользователей, на него строятся presigned-ссылки; пусто — `S3_ENDPOINT` |
| `DATABASE_URL`, `JWT_SECRET` | из Secret |
| `ADMIN_PASSWORD` | из Secret; пустой оставляет учётку admin нетронутой (как в v1) |
| `LOG_LEVEL` | `info` |
| `RESERVATION_TTL` | `10m` |

## Миграция с v1

- Данные v1 (пользователи, снапшоты) не переносятся: v2 разворачивается с чистой базой и пустыми бакетами, пользователи заводятся заново.
- NetBird-пиры инстансов v1 удаляются вручную; Docker-контейнеры v1 останавливаются.
