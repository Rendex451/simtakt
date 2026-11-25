# Модель данных: AURA v2

## PostgreSQL

### `users` — из v1 без изменений

### `gpus`

| Поле | Тип | Описание |
| --- | --- | --- |
| `uuid` | text, PK | UUID карты (`GPU-...`) |
| `node` | text | Имя ноды k3s |
| `index` | int | Индекс на ноде |
| `name` | text | Модель |
| `memory_total_mb` | int | Объём памяти |
| `slots` | int | Число слотов (по умолчанию `GPU_SLOTS`) |
| `state` | text | `active`, `missing` |
| `discovered_at` | timestamptz | Последнее обнаружение |

Уникальность `(node, index)` среди карт в состоянии `active`: пропавшая карта остаётся строкой `missing`, а её индекс может занять новая.

### `snapshots`

| Поле | Тип | Описание |
| --- | --- | --- |
| `id` | text, PK | `^[A-Za-z0-9_-]{1,64}$`, как в v1 |
| `instance_id` | text | Из какого инстанса |
| `name`, `description` | text | Как в v1 |
| `assets` | jsonb | Префиксы ассетов инстанса; подставляются при запуске из снапшота, если в запросе их нет |
| `has_scene` | bool | Экспорт сцены удался; `false` — снапшот только с конфигурацией |
| `owner` | text | Пользователь |
| `env` | text | Окружение |
| `isaac_version`, `image` | text | Для проверки совместимости (как в v1) |
| `s3_prefix` | text | `snapshots/<id>/` |
| `size_bytes` | bigint | |
| `created_at` | timestamptz | |

### `jobs`

| Поле | Тип | Описание |
| --- | --- | --- |
| `id` | text, PK | 8 hex |
| `name`, `owner`, `env` | text | |
| `image` | text | |
| `code_sha256` | text | Версия кода |
| `command` | jsonb | |
| `env_vars` | jsonb | Пользовательские переменные |
| `assets`, `datasets` | jsonb | Префиксы |
| `resume_from` | text, nullable | ID прошлого запуска |
| `node`, `gpu_uuid` | text | Где выполнялся |
| `status` | text | Последний известный статус |
| `exit_code` | int, nullable | |
| `oom_killed` | bool | Контейнер завершён по `OOMKilled` (статус `failed` с признаком) |
| `created_at`, `started_at`, `finished_at` | timestamptz | |

Таблица нужна, потому что Job и его под со временем удаляются, а история и результаты должны оставаться.

Операционные поля `jobs`: `gpu_index`, `k8s_name`, `job_uid`, `pod_name`, `pod_uid`,
`submitted`, `stop_requested`, `stop_grace_seconds`, `delete_requested`, `resources_deleted`,
`finalized`, `reason`, `artifacts_status`, `artifacts_reason`. Намерение остановки и выбранная
карта сохраняются до действий Kubernetes. `finalized` означает сохранение результата,
завершение всех контейнеров и снятие finalizer AURA; записи истории не удаляются.
Для Job без пода слот держится долговременным резервом, восстанавливаемым из БД до приёма
новых запросов. Утрата пода после его наблюдения не приводит к повторному запуску обучения.

### `schema_migrations`

Применённые миграции (`version`, `name`, `applied_at`); миграции встроены в бинарник менеджера и применяются при старте.

### `events`

| Поле | Тип | Описание |
| --- | --- | --- |
| `id` | bigserial | |
| `ts` | timestamptz | |
| `kind` | text | `instance`, `job`, `gpu`, `snapshot` |
| `object_id` | text | |
| `type` | text | `created`, `reserved`, `started`, `ready`, `stopped`, `failed`, ... |
| `node`, `gpu_uuid` | text, nullable | |
| `payload` | jsonb | Подробности, в том числе решение размещения: кандидаты и выбранная карта |

Журнал нужен для отладки и как трассы для экспериментов ВКР.

## Метки и аннотации подов

| Ключ | Тип | Значение |
| --- | --- | --- |
| `app.kubernetes.io/managed-by` | метка | `aura` |
| `aura.dev/kind` | метка | `instance`, `job`, `gpu-discovery` |
| `aura.dev/id` | метка | ID инстанса или обучения |
| `aura.dev/name` | метка | Имя из запроса |
| `aura.dev/env` | метка | `dev`, `prod` |
| `aura.dev/owner` | метка | Пользователь |
| `aura.dev/class` | метка | `session`, `training` (для будущей балансировки) |
| `aura.dev/profile` | метка | Профиль нагрузки, если задан |
| `aura.dev/gpu-uuid` | аннотация | Выбранная карта; источник `NVIDIA_VISIBLE_DEVICES` |
| `aura.dev/gpu-index` | аннотация | Индекс карты, для отображения |
| `aura.dev/snapshot-id` | аннотация | Снапшот, из которого создан инстанс |
| `aura.dev/created-at` | аннотация | RFC 3339 |

Ноды: метка `aura.dev/gpu=true` ставится при установке агента.

## S3

| Бакет | Ключи | Кто пишет |
| --- | --- | --- |
| `assets` | `<префикс>/...` | Пользователь (API менеджера или presigned PUT) |
| `assets` | `nvidia/isaac/5.1/...` | Скрипт копирования ассетов NVIDIA (FR-046) |
| `snapshots` | `<id>/scene.usd`, `<id>/config.json` | Контейнер синхронизации инстанса |
| `code` | `<sha256>.tar.gz` | Менеджер |
| `runs` | `<job-id>/...` | Sidecar обучения |

## Проекты и проверка политик

`projects` хранит id, name, owner, created_at. `project_versions` хранит id,
project_id, code_sha256, manifest, input_snapshot, inputs и created_at.
Версии доступны только для вставки. `jobs` дополнительно сохраняет project_id,
project_version, input_snapshot и наблюдаемый image_id.
`playbacks` хранит id, job_id, project_version, checkpoint, instance_id,
created_instance, owner, status, reason, script_run_id и created_at.
Состояние подготовки восстанавливается по этим полям.
