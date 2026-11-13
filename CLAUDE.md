# aura-mngr

AURA v2 — менеджер сессий Isaac Sim и обучения Isaac Lab на k3s. Отдельный Go-модуль
`aura-mngr`; каталог готов к выносу в собственный репозиторий. `scripts/scene_server.py`
исполняется **внутри** процесса Isaac Sim (`isaac-sim --exec`) и отдаёт HTTP-эндпоинты сцены.

## Спецификация

- `memory/constitution.md` — принципы проекта.
- `specs/001-aura-v2-k3s/` — `spec.md` (что и зачем), `plan.md` (как), `data-model.md`,
  `contracts/`, `tasks.md` (задачи по фазам), `quickstart.md` (приёмка на стенде).

Спецификация — источник правды. Если чего-то не хватает или есть противоречие, решение
согласуется и записывается в спецификацию до кода. Задачи из `tasks.md` выполняются по
порядку фаз; выполненная задача отмечается `[x]` в том же коммите.

Код v1 в корне репозитория `isaac-mngr` — справка, он не меняется.

## Документация

Документация (`README.md`, `API_Reference.md`, комментарии в коде) описывает **только
текущее состояние**. Она не ченджлог:

- никаких «раньше было X, теперь Y», «в отличие от предыдущей версии», «исправлено»;
- поведение формулируется в настоящем времени, как если бы оно было таким всегда;
- обоснование правила — это причина, по которой оно есть сейчас, а не история бага.

История изменений живёт в git: сообщения коммитов и описания PR. Там про «было/стало»
писать нужно — при ревью важно, что именно поменялось.

## Тесты

Чистые функции (спецификации подов и Job, выбор карты, статусы, валидация) покрываются
табличными тестами; взаимодействие с Kubernetes — через `k8s.io/client-go/kubernetes/fake`.

```bash
go test ./...                     # тестам с БД нужен DATABASE_TEST_DSN, иначе скип
# тестам S3 нужен S3_TEST_ENDPOINT, например SeaweedFS:
#   docker run -d -p 8333:8333 chrislusf/seaweedfs server -s3
# SeaweedFS без учётных записей не проверяет подписи; проверка размера в
# presigned PUT идёт, когда заданы S3_TEST_ACCESS_KEY и S3_TEST_SECRET_KEY и
# SeaweedFS запущен с этими ключами (-s3.config, как в deploy/k8s/seaweedfs.yaml)
# тесты скрипта fetch дополнительно запускают образ rclone через docker
# (RCLONE_TEST_IMAGE, по умолчанию rclone/rclone:1.75.2)
pytest scripts/test_scene_server.py scripts/test_script_upload.py scripts/test_training_scripts.py
```

`scene_server.py` тестируется на заглушках `omni`/`carb`/`pydantic` — эти модули есть
только внутри Isaac Sim.

## Проверки перед коммитом

CI нет; из каталога `aura-mngr/`:

```bash
go build ./... && go vet ./... && gofmt -l . && go test ./...
pytest scripts/test_scene_server.py scripts/test_script_upload.py scripts/test_training_scripts.py
```

Всё, что проверяется только на кластере, оформляется манифестами и инструкцией
(`deploy/spikes/` для фазы 0) и проверяется на стенде вручную.

## Git

Ветка `001-aura-v2-k3s`. Небольшие коммиты по задачам, пуш на контрольных точках фаз.
