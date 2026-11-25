# Контракт: объекты Kubernetes

Спецификации строятся чистыми функциями в `internal/k8s/podspec` и покрываются юнит-тестами без кластера. Ниже — эталонная форма; значения в `<...>` подставляет менеджер.

## Под инстанса

```yaml
apiVersion: v1
kind: Pod
metadata:
  name: aura-inst-<name>-<id>
  namespace: aura
  labels:
    app.kubernetes.io/managed-by: aura
    aura.dev/kind: instance
    aura.dev/class: session
    aura.dev/id: <id>
    aura.dev/name: <name>
    aura.dev/env: <dev|prod>
    aura.dev/owner: <user>
  annotations:
    aura.dev/gpu-uuid: <GPU-...>
    aura.dev/gpu-index: "<n>"
    aura.dev/snapshot-id: <sid>          # если инстанс из снапшота
    aura.dev/assets: '["g1_29dof/"]'     # префиксы ассетов (JSON), если заданы; снапшот запоминает их
    aura.dev/created-at: <RFC3339>
spec:
  nodeSelector:
    kubernetes.io/hostname: <node>
  runtimeClassName: nvidia
  restartPolicy: OnFailure               # always — если в запросе restart: always
  enableServiceLinks: false
  initContainers:
    - name: fetch                        # ассеты в кэш ноды (под flock), снапшот в /snapshots
      image: <RCLONE_IMAGE>
      command: ["/bin/sh", "-c"]
      args: ["<скрипт fetch: см. ниже>"]
      envFrom: [{secretRef: {name: aura-s3}}]
      volumeMounts:
        - {name: assets-cache, mountPath: /cache/assets}
        - {name: snapshots, mountPath: /snapshots}
        - {name: kit-cache, mountPath: /cache/kit}
    - name: sync                         # нативный sidecar: держит rclone для выгрузки снапшотов через exec
      image: <RCLONE_IMAGE>
      restartPolicy: Always
      command: ["/bin/sh", "-c", "trap 'exit 0' TERM; while true; do sleep 3600 & wait $!; done"]
      envFrom: [{secretRef: {name: aura-s3}}]
      volumeMounts:
        - {name: snapshots, mountPath: /snapshots}
  containers:
    - name: isaac-sim
      image: <ISAAC_SIM_IMAGE>
      command: ["/isaac-sim/runheadless.sh"]
      args:
        - --/exts/omni.services.transport.server.http/port=8111
        - --/app/livestream/port=49100
        - --/app/livestream/publicEndpointAddress=$(POD_IP)
        - --exec
        - /workspace/scripts/scene_server.py
        - --/persistent/isaac/asset_root/default=/data/assets/nvidia/isaac/5.1
        - --/persistent/isaac/asset_root/cloud=/data/assets/nvidia/isaac/5.1
         - --/aura/snapshotId=<sid>       # только если инстанс из снапшота
         - --/aura/snapshotHasScene=<true|false>  # из метаданных снапшота
      env:
        - name: POD_IP
          valueFrom: {fieldRef: {fieldPath: status.podIP}}
        - name: NVIDIA_VISIBLE_DEVICES
          valueFrom: {fieldRef: {fieldPath: "metadata.annotations['aura.dev/gpu-uuid']"}}
        - {name: NVIDIA_DRIVER_CAPABILITIES, value: all}
        - {name: ACCEPT_EULA, value: "Y"}
        - {name: PRIVACY_CONSENT, value: "Y"}
      ports:
        - {containerPort: 49100, protocol: TCP}
        - {containerPort: 47998, protocol: UDP}
        - {containerPort: 8111, protocol: TCP}
      startupProbe:                      # зависший старт → kubelet перезапускает контейнер, IP пода сохраняется
         httpGet: {path: /aura/ready, port: 8111}
        initialDelaySeconds: 30
        periodSeconds: 10
        timeoutSeconds: 5
        failureThreshold: 90             # до 15 минут: первый старт с пустым кэшем шейдеров долгий
      readinessProbe:
         httpGet: {path: /aura/ready, port: 8111}
        periodSeconds: 10
        timeoutSeconds: 5
        failureThreshold: 3
      volumeMounts:
        - {name: scripts, mountPath: /workspace/scripts, readOnly: true}
        - {name: assets-cache, mountPath: /data/assets, readOnly: true}
        - {name: snapshots, mountPath: /snapshots}
        - {name: kit-cache, mountPath: /isaac-sim/kit/cache}
  volumes:
    - name: scripts
      configMap: {name: aura-scene-server}
    - name: assets-cache
      hostPath: {path: /var/lib/aura/cache/assets, type: DirectoryOrCreate}
    - name: snapshots
      emptyDir: {}
    - name: kit-cache
      hostPath: {path: /var/lib/aura/kit-cache/<gpu-uuid>/session, type: DirectoryOrCreate}   # per-instance: .../session/<id>
```

**Скрипт `fetch`:** `chown <ISAAC_SIM_UID>:<ISAAC_SIM_UID> /cache/kit`; для каждого префикса ассетов — `flock /cache/assets/.aura-sync.lock rclone sync s3:assets/<префикс> /cache/assets/<префикс>`. Блокировка общая для кэша ноды: родительские и дочерние префиксы изменяют пересекающиеся каталоги. Если задан снапшот — `rclone copy s3:snapshots/<sid> /snapshots/<sid>`, проверка непустого `config.json` и, при `has_scene=true`, непустого `scene.usd`; каталог передаётся пользователю Isaac Sim. Признак `has_scene` передаётся также флагом `--/aura/snapshotHasScene=true|false`. Любая ошибка — ненулевой код, под не стартует, статус инстанса `failed` с причиной. Префикс без объектов для rclone не ошибка, поэтому наличие файлов проверяется и менеджером до резервирования карты, и init-контейнером после скачивания.

**Готовность сцены.** `/aura/health` отвечает HTTP 200, пока работает API, и сообщает состояние сцены и восстановления снапшота. `/aura/ready` отвечает 200 только при наличии сцены и успешном завершении восстановления; ожидание или ошибка дают 503 с причиной. Префикс `/aura/` отделяет эти маршруты от служебных health-маршрутов Kit, которые могут отвечать строкой `"OK"` независимо от состояния сцены. Config-only снапшот не требует `scene.usd`. Результат `open_stage_async` проверяется как `(success, error)`; неудачная загрузка не считается успехом.

**Права на кэш шейдеров.** Kubelet создаёт каталог `hostPath` с `DirectoryOrCreate` от `root` с правами `0755`, а `fsGroup` на `hostPath` не действует. Образ Isaac Sim работает от пользователя с uid `ISAAC_SIM_UID`, поэтому `fetch` (образ rclone работает от root) передаёт ему каталог кэша. Кэш ассетов пишет `fetch` от root, а Isaac Sim только читает его — передача прав не нужна. Образ Isaac Lab работает от root, у обучения `chown` нет.

**Пустая аннотация `aura.dev/gpu-uuid`** не даёт ошибки: под стартует без карты. `SessionPod` и `TrainingJob` не строят под без карты. Несуществующий UUID даёт `StartError` с сообщением `failed to get device handle from UUID`.

## Job обучения

```yaml
apiVersion: batch/v1
kind: Job
metadata:
  name: aura-job-<name>-<id>
  namespace: aura
  labels: {app.kubernetes.io/managed-by: aura, aura.dev/kind: job, aura.dev/id: <id>}
spec:
  backoffLimit: 0
  ttlSecondsAfterFinished: 86400
  template:
    metadata:
      labels:
        app.kubernetes.io/managed-by: aura
        aura.dev/kind: job
        aura.dev/class: training
        aura.dev/id: <id>
        aura.dev/name: <name>
        aura.dev/env: <env>
        aura.dev/owner: <user>
      annotations:
        aura.dev/gpu-uuid: <GPU-...>
        aura.dev/gpu-index: "<n>"
    spec:
      nodeSelector: {kubernetes.io/hostname: <node>}
      runtimeClassName: nvidia
      restartPolicy: Never
      terminationGracePeriodSeconds: <grace, по умолчанию 120>
      initContainers:
        - name: fetch                    # код, ассеты, датасеты, resume
          image: <RCLONE_IMAGE>
          command: ["/bin/sh", "-c"]
          args: ["<скрипт: code/<sha>.tar.gz → /workspace/code; ассеты и датасеты как у инстанса; runs/<resume>/ → /resume>"]
          envFrom: [{secretRef: {name: aura-s3}}]
          volumeMounts:
            - {name: code, mountPath: /workspace/code}
            - {name: assets-cache, mountPath: /cache/assets}
            - {name: resume, mountPath: /resume}
        - name: upload                   # нативный sidecar: зеркалирует /output, на TERM — финальная синхронизация
          image: <RCLONE_IMAGE>
          restartPolicy: Always
          command: ["/bin/sh", "-c"]
          args: ["trap 'rclone copy /output s3:runs/<id>; exit 0' TERM; while true; do rclone copy /output s3:runs/<id>; sleep 30 & wait $!; done"]
          envFrom: [{secretRef: {name: aura-s3}}]
          volumeMounts:
            - {name: output, mountPath: /output}
      containers:
        - name: train
          image: <ISAAC_LAB_IMAGE>
          command: <из запроса>
          workingDir: /workspace/code
          env:
            - name: NVIDIA_VISIBLE_DEVICES
              valueFrom: {fieldRef: {fieldPath: "metadata.annotations['aura.dev/gpu-uuid']"}}
            - {name: NVIDIA_DRIVER_CAPABILITIES, value: all}
            - {name: ACCEPT_EULA, value: "Y"}
            - {name: PRIVACY_CONSENT, value: "Y"}
            - {name: AURA_JOB_ID, value: <id>}
            - {name: AURA_OUTPUT_DIR, value: /output}
            - {name: AURA_RESUME_FROM, value: /resume}   # только если resume_from
            - {name: PATH, value: "/aura/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"}
            # + пользовательские переменные (ключи AURA_* и NVIDIA_* запрещены)
          volumeMounts:
            - {name: code, mountPath: /workspace/code, readOnly: true}
            - {name: assets-cache, mountPath: /data/assets, readOnly: true}
            - {name: output, mountPath: /output}
            - {name: resume, mountPath: /resume, readOnly: true}
            - {name: kit-cache, mountPath: /isaac-sim/kit/cache}
            - {name: train-bin, mountPath: /aura/bin, readOnly: true}
      volumes:
        - {name: code, emptyDir: {}}
        - {name: output, emptyDir: {}}
        - {name: resume, emptyDir: {}}
        - {name: assets-cache, hostPath: {path: /var/lib/aura/cache/assets, type: DirectoryOrCreate}}
        - {name: kit-cache, hostPath: {path: /var/lib/aura/kit-cache/<gpu-uuid>/training, type: DirectoryOrCreate}}
        - {name: train-bin, configMap: {name: aura-train-bin, defaultMode: 0755}}
```

**Точка входа.** В образе Isaac Lab нет `python` в `PATH`, а `isaaclab.sh -p` и `/isaac-sim/python.sh` запускают Python дочерним процессом shell, и SIGTERM до него не доходит. `/aura/bin/python` из ConfigMap `aura-train-bin` готовит то же окружение, что `python.sh`, и заменяет себя интерпретатором Isaac Sim через `exec`: Python становится PID 1, получает SIGTERM и сам отдаёт код выхода. Команда из запроса (`["python", "scripts/train.py", ...]`) выполняется без изменений.

**Статусы:** из состояния контейнера `train`: код 0 → `succeeded`; 75 → `checkpointed`; `OOMKilled` → `failed` (`oom_killed: true`); 137/143 после остановки через API → `stopped`; иной код → `failed`. Код выхода фиксируется в таблице `jobs`, как только informer его увидел.

**Остановка:** удаление пода с `gracePeriodSeconds` из запроса; процесс получает SIGTERM, затем SIGKILL. Sidecar получает SIGTERM после завершения `train` и делает финальную синхронизацию.

Перед удалением пода менеджер сохраняет `stop_requested`, удаляет Job с `Orphan` и
дожидается снятия его ownerReference. При повторе или перезапуске менеджера операция
продолжается из БД. Job использует `podReplacementPolicy: Failed`, чтобы не создавать
замену одновременно с завершающимся подом. Код 75 интерпретируется SimTakt по контейнеру
`train`, независимо от условия `Failed` Kubernetes Job.

Шаблон пода содержит finalizer `aura.dev/persist-job`. Менеджер сохраняет код выхода,
время завершения и результат выгрузки до снятия только своего finalizer с проверкой UID
и resourceVersion. Finalizer не продлевает время работы контейнеров. Native sidecar
запускается до `train`; startup probe ждёт установки обработчика TERM.
`train-upload` копирует `/output` каждые 30 секунд и при завершении; после успешной
финальной копии пишет `runs/<id>/.aura/complete.json` с `version=1`, `job_id`, `pod_uid`.
Пользовательский `.aura/` исключается из копирования. Отсутствующий маркер после
завершения sidecar означает ошибку выгрузки; ошибка доступа к S3 требует повтора проверки.
Код архива проверяется по SHA-256 перед распаковкой. Датасеты синхронизируются тем же
способом и под той же блокировкой, что ассеты. `/resume` не содержит служебный `.aura/`.
Корень NVIDIA-ассетов передаётся кодом обучения в SimulationApp или аргументами Kit
`--/persistent/isaac/asset_root/{default,cloud}=/data/assets/nvidia/isaac/5.1`;
для стандартного train.py Isaac Lab аргументы входят в `--kit_args`.

## Под обнаружения карт

```yaml
apiVersion: v1
kind: Pod
metadata:
  name: aura-gpu-discovery-<node>
  namespace: aura
  labels: {app.kubernetes.io/managed-by: aura, aura.dev/kind: gpu-discovery}
spec:
  nodeSelector: {kubernetes.io/hostname: <node>}
  runtimeClassName: nvidia
  restartPolicy: Never
  containers:
    - name: smi
      image: <ISAAC_SIM_IMAGE>          # уже есть на ноде, в нём есть nvidia-smi через runtime
      command: ["nvidia-smi", "--query-gpu=index,uuid,name,memory.total", "--format=csv,noheader,nounits"]
      env:
        - {name: NVIDIA_VISIBLE_DEVICES, value: all}
        - {name: NVIDIA_DRIVER_CAPABILITIES, value: utility}
```

## RBAC менеджера

```yaml
rules:
  - apiGroups: [""]
    resources: ["pods"]
    verbs: ["get", "list", "watch", "create", "delete"]
  - apiGroups: [""]
    resources: ["pods/log"]
    verbs: ["get"]
  - apiGroups: [""]
    resources: ["pods/exec"]
    verbs: ["get", "create"]           # WebSocket — GET, SPDY — POST
  - apiGroups: ["batch"]
    resources: ["jobs"]
    verbs: ["get", "list", "watch", "create", "delete"]
  - apiGroups: [""]
    resources: ["configmaps"]
    verbs: ["get", "update"]          # ConfigMap со scene_server.py
```

`Role` в namespace `aura` плюс `ClusterRole` только на чтение `nodes` (`get`, `list`, `watch`).

## Манифесты `deploy/k8s`

| Файл | Содержимое |
| --- | --- |
| `namespace.yaml` | Namespace `aura` |
| `runtimeclass.yaml` | RuntimeClass `nvidia` (если k3s не создал сам) |
| `rbac.yaml` | ServiceAccount, Role, ClusterRole, привязки |
| `postgres.yaml` | StatefulSet + Service, том — PVC `local-path` на служебной ноде |
| `seaweedfs.yaml` | SeaweedFS с S3-шлюзом, том — PVC `local-path` на служебной ноде; Service `NodePort` 30333; Job создания бакетов |
| `manager.yaml` | Deployment (1 реплика, `Recreate`, служебная нода) + Service `NodePort` 30080 для API |
| `../../scripts` | `scripts/kustomization.yaml`: ConfigMap `aura-scene-server` из `scripts/scene_server.py` и `aura-train-bin` из `scripts/python` (exec-обёртка точки входа обучения); имена без хэша |
| `secrets.example.yaml` | `aura-s3`, `aura-db`, `aura-jwt` — шаблон, реальные значения не коммитятся. `aura-s3` хранит удалённое хранилище rclone `s3` в переменных `RCLONE_CONFIG_S3_*`: поды SimTakt получают его через `envFrom`, менеджер и SeaweedFS берут ключи из тех же полей |
| `kustomization.yaml` | Сборка всего выше |

Служебная нода — сервер k3s: служебные поды выбирают её по метке `node-role.kubernetes.io/control-plane: "true"`, которую k3s ставит сам. API менеджера и S3 доступны пользователям по `NodePort` 30080 и 30333 на NetBird-адресе служебной ноды (`S3_PUBLIC_ENDPOINT`), потому что сеть сервисов k3s в NetBird не маршрутизируется, а presigned-ссылки открываются с машин пользователей.
