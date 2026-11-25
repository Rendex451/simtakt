# Cartpole: обучение и воспроизведение

`train.py` использует задачу `Isaac-Cartpole-Direct-v0` из Isaac Lab 2.3.2 и PPO
RSL-RL 3.1.2. Архив кода для SimTakt Jobs содержит `train.py` в корне.

```bash
tar -czf /tmp/aura-cartpole-code.tar.gz -C examples/jobs/cartpole train.py
```

В Jobs: загрузить архив, команда
`python train.py --headless --device cuda:0 --num_envs 512 --iterations 300`.
Префиксы ассетов:

```text
nvidia/isaac/5.1/Isaac/IsaacLab/Robots/Classic/Cartpole/
nvidia/isaac/5.1/Isaac/Environments/Grid/
```

Все результаты пишутся в `/output`: `model_final.pt`, `policy.json`, `policy-manifest.json`,
`evaluation.json`, периодические чекпоинты и TensorBoard events.
При SIGTERM обучение сохраняет чекпоинт и выходит с 75;
`resume_from` загружает `model_final.pt` из `/resume`.

## Получение результатов

После `succeeded` и `Files: ready` открыть Jobs → Files и сохранить:

- `model_final.pt` — чекпоинт с состоянием обучения;
- `policy.json` — веса actor без зависимости от PyTorch;
- `evaluation.json` — длительности эпизодов, лимит около 300 шагов.

Ссылки на файлы действуют час; список Files выдаёт новые ссылки при открытии.
Готовность файла подтверждается состоянием выгрузки, отдельно от статуса процесса.

## Просмотр в Isaac Sim

Скачать `policy.json` на ноутбук и встроить её в скрипт:

```bash
python3 examples/jobs/cartpole/prepare_playback.py ~/Downloads/policy.json \
  --output /tmp/cartpole_playback.py
```

В SimTakt создать **новый тестовый инстанс** с двумя префиксами ассетов выше.
В карточке готового инстанса нажать Python, выбрать `/tmp/cartpole_playback.py`
и нажать Upload and run. Результат и ошибка запуска отображаются в диалоге,
последующий вывод обработчиков — в Instance logs. Открыть стрим для просмотра.
Скрипт создаёт новую сцену, заменяя текущую сцену этого инстанса.
Пол создаётся процедурно как USD mesh с коллизией; полный каталог NVIDIA-ассетов
для него не требуется. Cartpole загружается из локального кэша по явному пути.
Для запуска через Script Editor файл, доступный внутри контейнера, открывается
через File → Open; путь ноутбука не является путём контейнера.

Управление начинается автоматически; Pause останавливает физику.
Политика выполняется на CPU без PyTorch, физический шаг — 1/120 секунды,
действие обновляется раз в два физических шага. Сила на каретке масштабируется
на 100 и ограничивается 400 Н. Начальный угол, демпфирование и порядок наблюдений
соответствуют задаче обучения. Эпизод сбрасывается через 5 секунд либо после падения.
В консоли строки `[cartpole] episode=... seconds=... failed=...` показывают исходы.

Генератор и математическое вычисление actor проверяются без Isaac Sim:

```bash
python3 -m unittest discover -s examples/jobs/cartpole -p test_playback.py
```

Физика и просмотр проверяются на стенде с Isaac Sim 5.1.

Источники: [задача и наблюдения](https://github.com/isaac-sim/IsaacLab/blob/v2.3.2/source/isaaclab_tasks/isaaclab_tasks/direct/cartpole/cartpole_env.py),
[параметры робота](https://github.com/isaac-sim/IsaacLab/blob/v2.3.2/source/isaaclab_assets/isaaclab_assets/robots/cartpole.py),
[SingleArticulation](https://docs.isaacsim.omniverse.nvidia.com/5.1.0/py/source/extensions/isaacsim.core.prims/docs/index.html#isaacsim.core.prims.SingleArticulation).

## Проект через GUI SimTakt

Во вкладке Projects действие From Cartpole template сохраняет `train.py` и `aura.yaml`
как версию проекта. Training command и Seed редактируются перед Save new version.
Train selected version создаёт обучение на закреплённых входных данных.
После завершения и Files: ready действие View in simulator подготавливает сессию
и показывает адрес для Isaac Sim Streaming Client. Веса actor подключаются отдельным
файлом. Манифест политики связывает `model_final.pt` с экспортом и его SHA-256.
Seed обучения берётся из переменной `SEED`, заданной версией проекта.
