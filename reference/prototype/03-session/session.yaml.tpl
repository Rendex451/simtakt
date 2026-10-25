# Сессия Isaac Sim = один под. Адрес сессии — IP самого пода из сети подов его ноды
# (выдаётся k3s автоматически). Пользователи доходят до него через маршрут NetBird
# «/24 этой ноды → через пир этой ноды». Под узнаёт свой IP через Downward API
# и передаёт его Isaac Sim, чтобы клиент слал медиа именно туда.
apiVersion: v1
kind: Pod
metadata:
  name: ${SESSION_NAME}
  namespace: aura-proto
  labels:
    app: aura-session
    session: ${SESSION_NAME}
spec:
  runtimeClassName: nvidia
  # Обе тестовые сессии на одной ноде: проверяем, что у каждой свой адрес и порты не конфликтуют
  nodeName: ${GPU_NODE}
  restartPolicy: Never
  containers:
    - name: isaac-sim
      image: ${ISAAC_SIM_IMAGE}
      command: ["/isaac-sim/runheadless.sh"]
      args:
        - --/exts/omni.services.transport.server.http/port=8111
        - --/app/livestream/port=49100
        - --/app/livestream/publicEndpointAddress=$(POD_IP)
        - --exec
        - /workspace/scripts/scene_server.py
      env:
        - name: POD_IP
          valueFrom:
            fieldRef:
              fieldPath: status.podIP
        - name: ACCEPT_EULA
          value: "Y"
        - name: PRIVACY_CONSENT
          value: "Y"
      ports:
        - containerPort: 49100
          protocol: TCP
        - containerPort: 47998
          protocol: UDP
        - containerPort: 8111
          protocol: TCP
      resources:
        limits:
          nvidia.com/gpu: 1
      readinessProbe:
        httpGet:
          path: /health
          port: 8111
        initialDelaySeconds: 30
        periodSeconds: 10
        failureThreshold: 90   # первый старт с пустым кэшем шейдеров бывает долгим
      volumeMounts:
        - name: scripts
          mountPath: /workspace/scripts
          readOnly: true
        - name: kit-cache
          mountPath: /isaac-sim/kit/cache
  volumes:
    - name: scripts
      configMap:
        name: scene-server
    # Для прототипа кэш шейдеров не сохраняется между перезапусками.
    # В AURA v2 — постоянный том на ноде, как сейчас isaac-cache-* у текущего менеджера.
    - name: kit-cache
      emptyDir: {}
