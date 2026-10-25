# Просмотрщик — статическая страница, собранная из 04-viewer.
# nginx на служебной ноде отдаёт её из каталога ${VIEWER_DIR}; образ просмотрщика
# собирать не нужно. Открывается по адресу любой ноды и порту ${VIEWER_NODEPORT}.
apiVersion: apps/v1
kind: Deployment
metadata:
  name: aura-viewer
  namespace: aura-proto
spec:
  replicas: 1
  selector:
    matchLabels: {app: aura-viewer}
  template:
    metadata:
      labels: {app: aura-viewer}
    spec:
      nodeSelector:
        kubernetes.io/hostname: ${SERVICE_NODE}
      containers:
        - name: nginx
          image: nginx:1.27-alpine
          ports:
            - containerPort: 80
          volumeMounts:
            - name: site
              mountPath: /usr/share/nginx/html
              readOnly: true
      volumes:
        - name: site
          hostPath:
            path: ${VIEWER_DIR}
            type: Directory
---
apiVersion: v1
kind: Service
metadata:
  name: aura-viewer
  namespace: aura-proto
spec:
  type: NodePort
  selector: {app: aura-viewer}
  ports:
    - port: 80
      targetPort: 80
      nodePort: ${VIEWER_NODEPORT}
