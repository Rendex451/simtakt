#!/bin/sh
# Копирует выбранные префиксы ассетов NVIDIA (Assets/Isaac/5.1 облачного
# хранилища NVIDIA) в бакет assets SimTakt под nvidia/isaac/5.1/ (FR-046).
# Запускается с машины, у которой есть доступ и к облаку NVIDIA, и к S3 SimTakt
# (NodePort 30333 по NetBird):
#
#   S3_ENDPOINT=http://100.120.128.103:30333 S3_ACCESS_KEY=aura S3_SECRET_KEY=... \
#     ./deploy/nvidia-assets.sh [префикс ...]
#
# Префиксы — относительно Assets/Isaac/5.1/ и оканчиваются на "/". Без
# аргументов копируются префиксы задачи Cartpole из Isaac Lab. Повторный запуск
# докачивает только изменившиеся файлы. rclone берётся из образа RCLONE_IMAGE
# через docker.
# HTTP_PROXY/HTTPS_PROXY и NO_PROXY (также в нижнем регистре) передаются в
# контейнер. При --network host локальный SOCKS-прокси доступен по 127.0.0.1;
# адрес S3 SimTakt включается в NO_PROXY для прямого доступа через NetBird.
set -eu
: "${S3_ENDPOINT:?задайте S3_ENDPOINT — адрес S3 SimTakt, например http://100.120.128.103:30333}"
: "${S3_ACCESS_KEY:?задайте S3_ACCESS_KEY}"
: "${S3_SECRET_KEY:?задайте S3_SECRET_KEY}"
RCLONE_IMAGE="${RCLONE_IMAGE:-rclone/rclone:1.75.2}"
SOURCE=nvidia:omniverse-content-production/Assets/Isaac/5.1
DEST=aura:assets/nvidia/isaac/5.1

if [ "$#" -eq 0 ]; then
  set -- Isaac/IsaacLab/Robots/Classic/Cartpole/ Isaac/Environments/Grid/
fi

rclone() {
  docker run --rm --network host \
    -e HTTP_PROXY -e HTTPS_PROXY -e NO_PROXY \
    -e http_proxy -e https_proxy -e no_proxy \
    -e RCLONE_CONFIG_NVIDIA_TYPE=s3 \
    -e RCLONE_CONFIG_NVIDIA_PROVIDER=AWS \
    -e RCLONE_CONFIG_NVIDIA_REGION=us-west-2 \
    -e RCLONE_CONFIG_AURA_TYPE=s3 \
    -e RCLONE_CONFIG_AURA_PROVIDER=SeaweedFS \
    -e RCLONE_CONFIG_AURA_ENDPOINT="$S3_ENDPOINT" \
    -e RCLONE_CONFIG_AURA_ACCESS_KEY_ID="$S3_ACCESS_KEY" \
    -e RCLONE_CONFIG_AURA_SECRET_ACCESS_KEY="$S3_SECRET_KEY" \
    "$RCLONE_IMAGE" "$@"
}

for prefix in "$@"; do
  case "$prefix" in
    */) ;;
    *) echo "префикс должен оканчиваться на /: $prefix" >&2; exit 1 ;;
  esac
  echo "== $prefix"
  rclone size "$SOURCE/$prefix"
  rclone copy "$SOURCE/$prefix" "$DEST/$prefix" --transfers 16 --checkers 32 --stats 30s --stats-one-line
  rclone size "$DEST/$prefix"
done
