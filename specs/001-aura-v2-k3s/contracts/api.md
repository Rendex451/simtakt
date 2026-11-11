# Контракт: HTTP API

База — API v1: тот же chi-роутер, JWT, роли и проверка окружения. Ниже — эндпоинты v2; отличия от v1 помечены.

## Общее

- Аутентификация: `Authorization: Bearer <JWT>`, как в v1.
- Ошибки: `{"error": "<текст>"}` с кодом HTTP.
- `id` инстансов и обучений — 8 hex-символов.

## Аутентификация и пользователи — без изменений

`POST /auth/login`, `GET/POST /auth/users`, `PUT /auth/users/{username}/password`, `DELETE /auth/users/{username}`.

## Ноды и карты

### `GET /nodes`

```json
[
  {
    "name": "etu-pc-6",
    "ready": true,
    "address": "100.120.128.106",
    "gpus": [
      {"index": 0, "uuid": "GPU-...", "name": "NVIDIA RTX A5000", "memory_total_mb": 24564,
       "slots": 4, "used_slots": 2, "state": "active",
       "workloads": [{"kind": "instance", "id": "a1b2c3d4", "name": "warehouse"}]}
    ]
  }
]
```

*Отличие от v1:* ноды из Kubernetes, а не из `nodes.json`; карты — вложенным списком.

### `POST /nodes/{node}/discover` — admin

Повторно обнаружить карты ноды. `202`.

## Инстансы

### `POST /instances` — требует права `dev`

```json
{
  "name": "warehouse",
  "env": "dev",
  "node_id": "etu-pc-6",
  "gpu_id": "1",
  "snapshot_id": "",
  "assets": ["g1_29dof/", "warehouse/"],
  "restart": "on-failure"
}
```

| Поле | Обязательно | Правила |
| --- | --- | --- |
| `name` | да, кроме инстанса из снапшота | `namePattern` из v1 (`^[A-Za-z0-9][A-Za-z0-9_.-]{0,48}$`), и имя оканчивается буквой или цифрой: оно хранится в метке `aura.dev/name`. Имя пода строится из него в нижнем регистре, `_` и `.` заменяются на `-` |
| `env` | нет | `dev` по умолчанию; должно быть разрешено пользователю; `prod` — только admin |
| `node_id` | нет | Нода с `aura.dev/gpu=true` |
| `gpu_id` | нет | Индекс на ноде или UUID; только вместе с `node_id` (иначе `400`); карта должна быть на этой ноде (иначе `404`) |
| `snapshot_id` | нет | Существующий снапшот (иначе `404`); проверка совместимости как в v1 |
| `assets` | нет | Префиксы бакета `assets`, каждый оканчивается на `/`; под каждым есть хотя бы один объект (иначе `404`) |
| `restart` | нет | `on-failure` (по умолчанию) или `always` |

**Инстанс из снапшота** открывается на любой ноде: `node_id` и `gpu_id` — из запроса, по общим правилам. Пустые `name`, `env` и `assets` запроса берутся из снапшота: имя снапшота должно подходить под правила имени инстанса (иначе `400`), `assets` — префиксы, с которыми работал инстанс снапшота. *Отличие от v1:* там `name` и `env` брались из снапшота всегда, а нода — из снапшота со сценой. Версия Isaac Sim снапшота сравнивается с `ISAAC_SIM_VERSION`: другая мажорная — `409`, другая минорная — заголовок ответа `Warning: 299 - <текст>`.

До резервирования карты проверяются непустой `config.json` и, при `has_scene=true`, непустой `scene.usd` в S3. Отсутствующий файл — `404`, пустой обязательный файл — `409`. Ошибка S3 не маскируется под отсутствие снапшота. После скачивания init-контейнер повторно проверяет файлы; повреждённый снапшот не заменяется пустой сценой.

**Ответ `201`** — сразу, до создания пода (*отличие от v1:* был `"id": "pending"`):

```json
{"id": "a1b2c3d4", "name": "warehouse", "status": "creating",
 "node_id": "etu-pc-6", "gpu_id": "1", "gpu_uuid": "GPU-..."}
```

**Ошибки:** `400` валидация; `403` нет прав на окружение; `404` нода, карта, снапшот или префикс ассетов не найдены; `409` указанная карта или нода заполнена, нода не готова (`NotReady`) или снапшот несовместим; `429` в кластере нет свободных слотов.

### `GET /instances`, `GET /instances/{id}`

```json
{
  "id": "a1b2c3d4", "name": "warehouse", "env": "dev", "owner": "dubrovin_d",
  "status": "ready",
  "node_id": "etu-pc-6", "gpu_id": "1", "gpu_uuid": "GPU-...",
  "stream_address": "10.142.1.15",
  "webrtc_url": "10.142.1.15:49100",
  "from_snapshot": "",
  "restarts": 0,
  "created_at": "2026-10-25T12:00:00Z"
}
```

`status`: `creating`, `fetching` (init-контейнер), `starting`, `ready`, `restarting`, `stopped`, `failed`. У `failed` (и у `creating`, если под не назначается на ноду) есть поле `reason` с причиной. `GET /instances` отдаёт `{"instances": [...]}`, как в v1. *Отличие от v1:* адрес — IP пода вместо NetBird IP.

### `DELETE /instances/{id}` — владелец или admin

Удаляет под в фоне. `202`. Запрос согласован с незавершённым созданием или перезапуском: под не появляется заново после удаления, резерв держится до окончания операции и удаления пода. Повторный запрос во время удаления возвращает `202`. Ошибка фонового удаления записывается в журнал и причину состояния инстанса; запрос можно повторить.

### `POST /instances/{id}/restart` — владелец или admin

Пересоздаёт под с той же спецификацией и той же картой; слот карты занят всё время пересоздания. IP и адрес стрима меняются. `202`; `409`, если у инстанса нет пода либо уже выполняется создание, перезапуск или удаление.

### `GET /instances/{id}/logs?tail=N`, `GET /instances/{id}/health` — как в v1

Логи — `text/plain` из `pods/log` контейнера `isaac-sim`, `tail` по умолчанию 200. `health`: `id`, `status`, `scene_server_status` (`ok` только при `status=ok` в JSON `scene_server /aura/health`, иначе `starting_or_offline`), `node_id`, `stream_address`. Публичный URL менеджера `/instances/{id}/health` не зависит от служебных маршрутов Kit.

### `POST /instances/{id}/scene/load`, `/scene/reset`, `/script/exec` — прокси как в v1

Запрос уходит в `scene_server` по IP пода, его код и тело возвращаются как есть. Тело запроса — до 1 МБ (`413`). У пода ещё нет IP — `424`; `scene_server` не ответил — `502`.

### `POST /instances/{id}/stream/reset` — новое

Прокси в `scene_server` `POST /stream/reset`. Ответ `scene_server` передаётся как есть.

### `POST /instances/{id}/snapshot`

```json
{"snapshot_id": "warehouse-v3"}
```

Ответ `201` с метаданными снапшота. *Отличие от v1:* сцена уходит в S3, снапшот не привязан к ноде.

## Снапшоты

Снапшот — сцена инстанса и её метаданные в `snapshots/<sid>/` бакета S3 (`scene.usd`, `config.json`) и строка в таблице `snapshots`. `sid` — 12 hex-символов.

### `POST /instances/{id}/snapshot`

Доступно любому вошедшему пользователю, как в v1; он становится владельцем снапшота.

```json
{"name": "v1-baseline", "description": "До рефакторинга reward-функции"}
```

Менеджер просит `scene_server` экспортировать сцену в `/snapshots/<sid>/scene.usd`, выгружает каталог в S3 из контейнера `sync` пода, кладёт рядом `config.json` и записывает строку в базу. Ответ синхронный: снапшот появляется в списке только целиком выгруженным; на всё отводится 10 минут.

**Ответ `201`:** `{"snapshot_id": "a1b2c3d4e5f6", "has_scene": true, "status": "ok"}`.

`has_scene: true` — только если `scene_server` подтвердил запись файла (`{"status": "ok"}`). Любой другой исход экспорта (сцена не загружена, `scene_server` недоступен) даёт снапшот только с конфигурацией, `has_scene: false`, причина — в логе менеджера.

**Ошибки:** `400` битый JSON; `404` инстанс не найден; `409` у инстанса нет пода; `500` не удалось выгрузить сцену или записать метаданные — снапшот не создаётся, выгруженное удаляется.

### `GET /snapshots`

`{"snapshots": [...]}` в порядке `snapshot_id`; пустой список — `[]`.

### `GET /snapshots/{sid}`

```json
{
  "snapshot_id": "a1b2c3d4e5f6",
  "name": "v1-baseline",
  "description": "...",
  "created_at": 1749600000,
  "has_scene": true,
  "isaac_sim_version": "5.1.0",
  "instance": {"env": "dev", "script_path": "/workspace/scripts/scene_server.py"},
  "instance_id": "a1b2c3d4",
  "owner": "dubrovin_d",
  "image": "nvcr.io/nvidia/isaac-sim:5.1.0",
  "assets": ["g1_29dof/"],
  "size_bytes": 10485760
}
```

*Отличие от v1:* в `instance` нет `node_id` и `gpu_id` — снапшот открывается на любой ноде, а индекс карты без ноды ничего не значит; добавлены `instance_id`, `owner`, `image`, `assets` (префиксы ассетов инстанса, из аннотации `aura.dev/assets` его пода), `size_bytes`. `isaac_sim_version` — значение `ISAAC_SIM_VERSION` менеджера на момент снапшота. `size_bytes` — размер выгруженной сцены, без `config.json`. `config.json` в S3 — тот же объект.

**Ошибки:** `404` снапшот не найден или `sid` невалиден.

### `DELETE /snapshots/{sid}`

Удаляет объекты `snapshots/<sid>/` из S3 и строку из базы. Удалить может владелец снапшота или admin (`403`). Удаление несуществующего снапшота успешно, как в v1.

**Ответ `204`.** **Ошибки:** `400` `sid` вне `[A-Za-z0-9_-]{1,64}`; `403` не владелец и не admin.

## Ассеты — новое

### `GET /assets?prefix=...`

Один уровень бакета `assets` под префиксом, как содержимое папки: вложенные префиксы и объекты непосредственно под ним. `prefix` пустой (корень бакета) или оканчивается на `/`, иначе `400`. Доступно любому вошедшему пользователю.

```json
{
  "prefix": "g1_29dof/",
  "prefixes": ["g1_29dof/meshes/"],
  "objects": [{"key": "g1_29dof/g1.usd", "size_bytes": 1048576, "last_modified": "2026-10-26T12:00:00Z"}]
}
```

### `POST /assets/uploads` — требует права `dev`

```json
{"key": "g1_29dof/meshes/pelvis.usd", "size_bytes": 1048576}
```

Ответ `200`: `{"url": "<presigned PUT>", "expires_at": "..."}`. Клиент загружает файл напрямую в S3 запросом `PUT` с телом ровно `size_bytes` байт: размер входит в подпись. Ссылка действует 1 час. Существующий объект перезаписывается.

| Поле | Правила |
| --- | --- |
| `key` | Непустой, не длиннее 1024 байт, не начинается и не оканчивается на `/`, без сегментов `.`, `..` и пустых; ключи под `nvidia/` — только admin (`403`): там лежит копия ассетов NVIDIA (FR-046) |
| `size_bytes` | От 1 до 5 ГиБ (предел одного `PUT` в S3); файлы больше загружаются в S3 через rclone |

**Ошибки:** `400` валидация; `403` нет прав на окружение или на префикс `nvidia/`.

## Код — новое

### `GET /code/{sha256}`

`200`, если архив есть; `404` — нет.

## Обучение — новое

### `POST /jobs` — multipart: `spec` (JSON) + `code` (tar.gz, необязательно, если `code_sha256` уже в S3)

```json
{
  "name": "g1-flat",
  "env": "dev",
  "image": "",
  "code_sha256": "",
  "command": ["python", "scripts/train.py", "--task", "G1-Flat-Own-v0", "--headless"],
  "env_vars": {"NUM_ENVS": "4096"},
  "assets": ["g1_29dof/"],
  "datasets": [],
  "node_id": "", "gpu_id": "",
  "resume_from": "",
  "stop_grace_seconds": 120
}
```

`node_id`, `gpu_id` и `assets` — по тем же правилам, что у `POST /instances`. `image` пустой — `ISAAC_LAB_IMAGE`; иной — только admin. Размер архива — не больше 100 МБ (`413`).

**Ответ `201`:** `{"id": "...", "status": "creating", "node_id": "...", "gpu_id": "...", "gpu_uuid": "...", "code_sha256": "..."}`.

### `GET /jobs`, `GET /jobs/{id}`

Статус, код выхода, `oom_killed`, нода и карта, время старта и завершения, `resume_from`. Данные из Job/пода, после их удаления — из таблицы `jobs`.

### `GET /jobs/{id}/logs?tail=N&follow=true`

### `POST /jobs/{id}/stop`

`{"grace_seconds": 120}` — необязательно. `202`.

### `DELETE /jobs/{id}`

Удаляет Job и под; результаты в S3 остаются. `409`, если обучение ещё работает.

### `GET /jobs/{id}/files`

`[{"key": "model_2000.pt", "size_bytes": 4194304, "url": "<presigned GET>"}]`.
