# T050-S: Python PID 1 → SIGTERM → checkpoint 75 → финальная выгрузка

Проверка использует `podspec.TrainingJob`, exec-обёртку `scripts/python`, native
sidecar `train-upload` и пример `examples/jobs/checkpoint/train.py`. Пример запускает
`SimulationApp`, а затем устанавливает обработчик SIGTERM. Это не RL-бенчмарк:
проверяется жизненный цикл, кэш шейдеров обучения и сохранность результата.

## Условия

- На GPU-ноде импортированы Isaac Lab 2.3.2 и rclone 1.75.2; карта свободна.
- В namespace `aura` есть Secret `aura-s3` и бакеты `code`, `runs`.
- Новый каталог `scripts/` находится на служебной ноде в `~/simtakt/scripts/`.
- На ноутбуке есть Go, Docker, Python 3, `jq`, `sha256sum`, `tar` и доступ к S3.
- Команды ноутбука выполняются из `simtakt/`. Kubernetes доступен только на
  служебной ноде по SSH; kubeconfig на ноутбуке не нужен.

Job содержит finalizer `aura.dev/persist-job`. При прямом запуске манифеста без
строки `jobs` его снимает оператор **после** сохранения статусов и проверки S3. Не запускать
другие Job с этим finalizer без процедуры очистки ниже.

## 1. На ноутбуке: доверенный тестовый архив

```bash
set -o pipefail
WORK=$(mktemp -d)
ID=$(python3 -c 'import secrets; print(secrets.token_hex(4))')
tar -czf "$WORK/code.tar.gz" -C examples/jobs/checkpoint train.py
SHA=$(sha256sum "$WORK/code.tar.gz" | cut -d' ' -f1)

export RCLONE_CONFIG_S3_TYPE=s3
export RCLONE_CONFIG_S3_PROVIDER=SeaweedFS
export RCLONE_CONFIG_S3_ENDPOINT=http://100.120.128.103:30333
read -r -p 'S3 access key: ' RCLONE_CONFIG_S3_ACCESS_KEY_ID
read -r -s -p 'S3 secret key: ' RCLONE_CONFIG_S3_SECRET_ACCESS_KEY
echo
export RCLONE_CONFIG_S3_ACCESS_KEY_ID RCLONE_CONFIG_S3_SECRET_ACCESS_KEY

s3() {
  docker run --rm -i --network host -v "$WORK:/spike:ro" \
    -e RCLONE_CONFIG_S3_TYPE -e RCLONE_CONFIG_S3_PROVIDER \
    -e RCLONE_CONFIG_S3_ENDPOINT -e RCLONE_CONFIG_S3_ACCESS_KEY_ID \
    -e RCLONE_CONFIG_S3_SECRET_ACCESS_KEY \
    rclone/rclone:1.75.2 "$@"
}
s3 copyto /spike/code.tar.gz "s3:code/$SHA.tar.gz"
```

Архив создан из одного известного файла. Это временный путь стендового spike;
пользовательские архивы принимает и проверяет API задачи T052, не этот рендерер.
Ключи S3 не выводятся в лог и не присылаются вместе с результатами.

## 2. Рендер Job на ноутбуке

Подставить фактическую ноду и UUID из `GET /nodes`:

```bash
NODE=etu-pc-1
GPU=GPU-56149cc7-7c19-ec8b-3100-b592ac88b639
go run ./deploy/spikes/training-render \
  -id "$ID" -node "$NODE" -gpu "$GPU" -code-sha256 "$SHA" \
  > "$WORK/job.json"
JOB=$(jq -r '.metadata.name' "$WORK/job.json")
jq '{name:.metadata.name,node:.spec.template.spec.nodeSelector,
     finalizers:.spec.template.metadata.finalizers}' "$WORK/job.json"
scp "$WORK/job.json" "dubrovin_d@etu-pc-3:/home/dubrovin_d/$JOB.json"
printf 'ID=%s\nJOB=%s\n' "$ID" "$JOB"
```

Запомнить напечатанные ID и JOB; не заменять их ID другого запуска.

## 3. На служебной ноде по SSH: запуск

```bash
cd ~/simtakt
k() { sudo k3s kubectl -n aura "$@"; }
k apply -k scripts
JOB=<имя из шага 2>
k apply -f "$HOME/$JOB.json"
k get pods -l "job-name=$JOB" -o wide -w
```

Когда под создан, остановить только просмотр (`Ctrl+C`). Затем:

```bash
POD=$(k get pods -l "job-name=$JOB" -o jsonpath='{.items[0].metadata.name}')
k logs "$POD" -c fetch
k logs -f "$POD" -c train
```

Ожидание: `TRAIN_READY pid=1`, путь `/isaac-sim/kit/python/bin/python3`.
Дождаться этой строки и остановить просмотр (`Ctrl+C`), не сам Job. Если fetch
или запуск неуспешен, сохранить логи и выполнить очистку ниже; не считать шаг
доставки сигнала пройденным.

## 4. Остановка без повторного создания пода

На служебной ноде:

```bash
k delete job "$JOB" --cascade=orphan --wait=true --timeout=60s
k delete pod "$POD" --grace-period=120 --wait=false
k logs -f "$POD" -c upload
```

Ожидание: `final copy complete; marker uploaded`. После завершения sidecar:

```bash
k get pod "$POD" -o json > "$HOME/$JOB.result.json"
python3 - "$HOME/$JOB.result.json" <<'PY'
import json, sys
p = json.load(open(sys.argv[1]))
print('pod_uid:', p['metadata']['uid'])
for key in ('containerStatuses', 'initContainerStatuses'):
    for c in p.get('status', {}).get(key, []):
        print(c['name'], c['state'])
PY
k logs "$POD" -c train --tail=50
k get pods -l "job-name=$JOB" -o wide
```

`train`: exit 75; `upload`: exit 0; в логе `CHECKPOINT ... exit_code=75`.
Нового пода нет. Под с finalizer остаётся `Terminating` до шага 6; это ожидаемо.
Финальный статус пода сам по себе не заменяет код контейнера train.

## 5. На ноутбуке: проверка S3

В том же shell с ID, WORK и функцией s3:

```bash
s3 cat "s3:runs/$ID/checkpoint.json"
s3 cat "s3:runs/$ID/.aura/complete.json"
```

Ожидание: `checkpoint.json` содержит `step > 0` и `exit_code=75`; маркер —
`version=1`, нужный `job_id`, `pod_uid` из шага 4. В маркере нет пользовательского
содержимого каталога `.aura/`. Ошибка или отсутствие маркера — неуспешная выгрузка,
даже если train успел завершиться с 75.

## 6. На служебной ноде: сохранить результат и снять только finalizer SimTakt

Результат из шага 4 сохранить до очистки. При успешном прохождении снять только
`aura.dev/persist-job`, сохранив чужие finalizer и проверив resourceVersion:

```bash
PATCH=$(k get pod "$POD" -o json | python3 -c '
import json, sys
p=json.load(sys.stdin)
print(json.dumps({"metadata": {
  "resourceVersion":p["metadata"]["resourceVersion"],
  "finalizers":[f for f in p["metadata"].get("finalizers",[])
                if f != "aura.dev/persist-job"]}}))')
k patch pod "$POD" --type=merge -p "$PATCH"
k wait --for=delete "pod/$POD" --timeout=60s
```

Если проверка неуспешна, сначала сохранить логи train/fetch/upload и JSON пода.
Затем выполнить Orphan и удаление пода из шага 4 (если ещё не выполнены), дождаться
завершения контейнеров и снять только finalizer SimTakt тем же способом. Не снимать
finalizer работающего пода и не удалять namespace/PVC ради очистки spike.

## Продолжение и границы проверки

После успешной выгрузки можно отрендерить второй Job с новым `-id` и
`-resume-from <первый ID>`; fixture должен вывести `RESUMED step=...` и продолжить
с большего шага. В `resume` не копируется `.aura/complete.json`. Без маркера fetch
не запускает основной контейнер.

Эта проверка относится к прямому запуску манифеста без записи в `jobs`.
При запуске через API статусы сохраняет и finalizer снимает сервис обучения.
Приёмка API описана в `specs/001-simtakt-k3s/quickstart.md`.
