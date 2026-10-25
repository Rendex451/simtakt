#!/bin/sh
# T003. Готовит на GPU-ноде каталог для варианта t003-b: создан заранее,
# владелец — пользователь образа Isaac Sim. Запускается на ноде от root:
#   sudo AURA_UID=1234 ./t003-node-prep.sh
set -eu
AURA_UID="${AURA_UID:-1234}"
install -d -m 0755 /var/lib/aura /var/lib/aura/kit-cache /var/lib/aura/cache
install -d -m 0755 -o "$AURA_UID" -g "$AURA_UID" /var/lib/aura/kit-cache/spike-b
ls -ln /var/lib/aura/kit-cache
