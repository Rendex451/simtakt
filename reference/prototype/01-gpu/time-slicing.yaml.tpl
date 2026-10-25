# Конфиг NVIDIA device plugin: одна физическая GPU объявляется как ${GPU_REPLICAS} ресурса nvidia.com/gpu,
# чтобы сессия и обучение могли оказаться на одной карте.
version: v1
sharing:
  timeSlicing:
    resources:
      - name: nvidia.com/gpu
        replicas: ${GPU_REPLICAS}
