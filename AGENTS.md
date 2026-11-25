# SimTakt

Go-менеджер сессий Isaac Sim и обучения Isaac Lab на k3s. `scripts/scene_server.py`
работает внутри процесса Isaac Sim и обслуживает HTTP-эндпоинты сцены.

## Документация

- Спецификация, контракты, задачи и приёмка находятся в `specs/001-simtakt-k3s/`.
- Принципы проекта описаны в `memory/constitution.md`.
- Документация описывает текущее состояние в настоящем времени. История изменений живёт в Git.

## Проверки

```bash
go build ./...
go vet ./...
gofmt -l .
go test ./...
python -m pytest scripts/ examples/jobs/cartpole/test_playback.py
```

Тесты PostgreSQL используют `DATABASE_TEST_DSN`, тесты S3 используют `S3_TEST_ENDPOINT`,
`S3_TEST_ACCESS_KEY` и `S3_TEST_SECRET_KEY`. Для контейнерных тестов `fetch` нужен Docker
с образом `RCLONE_TEST_IMAGE` (по умолчанию `rclone/rclone:1.75.2`). Python-тесты
используют заглушки для модулей, доступных внутри Isaac Sim.
