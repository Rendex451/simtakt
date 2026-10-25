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
        - --/aura/snapshotId=<sid>       # только если инстанс из снапшота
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
      readinessProbe:
        httpGet: {path: /health, port: 8111}
        initialDelaySeconds: 30
        periodSeconds: 10
        failureThreshold: 90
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

**Скрипт `fetch`:** для каждого префикса ассетов — `flock /cache/assets/.lock-<префикс> rclone sync s3:assets/<префикс> /cache/assets/<префикс>`; если задан снапшот — `rclone copy s3:snapshots/<sid> /snapshots/<sid>`. Любая ошибка — ненулевой код, под не стартует, статус инстанса `failed` с причиной.

**Владелец каталогов** `/var/lib/aura/...` на нодах должен разрешать запись пользователю образа Isaac Sim; проверяется на стенде (задача в `tasks.md`).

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
            # + пользовательские переменные (ключи AURA_* и NVIDIA_* запрещены)
          volumeMounts:
            - {name: code, mountPath: /workspace/code, readOnly: true}
            - {name: assets-cache, mountPath: /data/assets, readOnly: true}
            - {name: output, mountPath: /output}
            - {name: resume, mountPath: /resume, readOnly: true}
            - {name: kit-cache, mountPath: /isaac-sim/kit/cache}
      volumes:
        - {name: code, emptyDir: {}}
        - {name: output, emptyDir: {}}
        - {name: resume, emptyDir: {}}
        - {name: assets-cache, hostPath: {path: /var/lib/aura/cache/assets, type: DirectoryOrCreate}}
        - {name: kit-cache, hostPath: {path: /var/lib/aura/kit-cache/<gpu-uuid>/training, type: DirectoryOrCreate}}
```

**Статусы:** из состояния контейнера `train`: код 0 → `succeeded`; 75 → `checkpointed`; `OOMKilled` → `failed` (`oom_killed: true`); 137/143 после остановки через API → `stopped`; иной код → `failed`. Код выхода фиксируется в таблице `jobs`, как только informer его увидел.

**Остановка:** удаление пода с `gracePeriodSeconds` из запроса; процесс получает SIGTERM, затем SIGKILL. Sidecar получает SIGTERM после завершения `train` и делает финальную синхронизацию.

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
    verbs: ["create"]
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
| `postgres.yaml` | StatefulSet + Service, том на служебной ноде (`nodeSelector`) |
| `seaweedfs.yaml` | SeaweedFS с S3-шлюзом + Service, том на служебной ноде; Job создания бакетов |
| `manager.yaml` | Deployment (1 реплика, служебная нода) + Service |
| `configmap-scene-server.yaml` | Генерируется kustomize из `scripts/scene_server.py` |
| `secrets.example.yaml` | `aura-s3`, `aura-db`, `aura-jwt` — шаблон, реальные значения не коммитятся |
| `kustomization.yaml` | Сборка всего выше |
