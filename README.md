# SimTakt

SimTakt управляет интерактивными сессиями Isaac Sim и запусками обучения Isaac Lab на общем кластере GPU с k3s. Из веб-интерфейса можно загрузить ассеты, закрепить версию проекта, запустить обучение и открыть поддерживаемую обученную политику в симуляторе.

Менеджер размещает нагрузки через Kubernetes API, хранит историю в PostgreSQL и файлы в S3. Интерфейс доступен по `/ui/`, стрим сессии открывается в Isaac Sim Streaming Client.

- [Развёртывание и приёмка](specs/001-simtakt-k3s/quickstart.md)
- [HTTP API](specs/001-simtakt-k3s/contracts/api.md)
- [Проекты и просмотр обученных моделей](specs/001-simtakt-k3s/contracts/projects.md)
- [План работ](specs/001-simtakt-k3s/tasks.md)
- [Шаблон обучения Cartpole](examples/jobs/cartpole/README.md)

## Разработка

Из корня репозитория с Go 1.26+ и Python с `pytest`:

```bash
go build ./...
go vet ./...
go test ./...
python -m pytest scripts/ examples/jobs/cartpole/test_playback.py
```

Развёртывание использует namespace `aura`, метки `aura.dev/*` и контракт `AURA_*` для совместимости с рабочими нагрузками и проектами стенда.
