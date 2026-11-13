"""
scene_server.py — запускается через: isaac-sim --exec /workspace/scripts/scene_server.py

Регистрирует HTTP-эндпоинты внутри процесса Isaac Sim через omni.services.
Внутренний порт: 8111 (задаётся менеджером флагом
--/exts/omni.services.transport.server.http/port=8111).

Эндпоинты:
  POST /scene/load        — загрузить USD-сцену без перезапуска
  POST /scene/reset       — перезагрузить текущую сцену
  POST /scene/export      — экспортировать текущую сцену в файл (для снапшотов)
  POST /script/exec       — выполнить Python-скрипт в контексте Isaac Sim
  POST /script/upload     — выполнить загруженный Python-файл
  GET  /script/runs/{id}  — состояние запуска и ошибок asyncio-задач
  GET  /aura/health       — доступность API и состояние сцены
  GET  /aura/ready        — готовность сцены (200 или 503)
  GET  /info              — метаданные инстанса
  GET  /stream/status     — расширения стриминга и их настройки
  POST /stream/reset      — перезапустить расширение WebRTC-стриминга
                            (освободить «залипшую» сессию без перезапуска Isaac Sim)
"""

import asyncio
import contextlib
import hashlib
import os
import platform
import secrets
import sys
import tempfile
import time
import traceback
from types import SimpleNamespace

import carb.settings
import omni
import omni.kit.app
import omni.usd
from fastapi.responses import JSONResponse
from omni.services.core import main as svc
from omni.services.core.routers import ServiceAPIRouter  # Импортируем класс роутера
from pydantic import BaseModel

# ─── Инициализация роутера ───────────────────────────────────────────────────

router = ServiceAPIRouter()

# ─── Загрузка сцены из снапшота при старте ────────────────────────────────────

SNAPSHOT_ID = None
SNAPSHOT_STATE = "none"
SNAPSHOT_ERROR = None


async def _open_stage(scene_path):
    """Kit сообщает об отказе через (success, error), а не только исключением."""
    ok, error = await omni.usd.get_context().open_stage_async(scene_path)
    if not ok:
        raise RuntimeError(error or f"failed to open stage: {scene_path}")


async def _load_snapshot_async(snap_id: str, scene_path: str):
    """Дождаться готовности Omniverse и открыть USD-сцену снапшота."""
    global SNAPSHOT_STATE, SNAPSHOT_ERROR
    SNAPSHOT_STATE = "loading"
    try:
        # USD-контекст готов после первого апдейта приложения.
        app = omni.kit.app.get_app()
        next_update = getattr(app, "next_update_async", None) or getattr(
            app, "get_next_update_async", None
        )
        if next_update is not None:
            await next_update()
        await _open_stage(scene_path)
        SNAPSHOT_STATE, SNAPSHOT_ERROR = "loaded", None
        print(f"[scene_server] Snapshot {snap_id} scene loaded: {scene_path}")
    except Exception as e:  # noqa: BLE001
        SNAPSHOT_STATE, SNAPSHOT_ERROR = "failed", str(e)
        print(f"[scene_server] Failed to load snapshot {snap_id} scene: {e}")


def _load_snapshot_on_start():
    """
    Если инстанс запущен из снапшота (передан --/aura/snapshotId=<id>),
    планируем загрузку сохранённой USD-сцены на цикле событий приложения.
    """
    global SNAPSHOT_ID, SNAPSHOT_STATE, SNAPSHOT_ERROR
    settings = carb.settings.get_settings()
    snap_id = settings.get_as_string("/aura/snapshotId")
    if not snap_id:
        return

    SNAPSHOT_ID = snap_id
    scene_path = f"/snapshots/{snap_id}/scene.usd"
    if not os.path.exists(scene_path):
        if settings.get_as_bool("/aura/snapshotHasScene"):
            SNAPSHOT_STATE, SNAPSHOT_ERROR = "failed", f"snapshot scene is missing: {scene_path}"
            print(f"[scene_server] {SNAPSHOT_ERROR}")
            return
        SNAPSHOT_STATE = "config_only"
        print(f"[scene_server] Snapshot {snap_id} has no saved scene, starting fresh")
        return

    SNAPSHOT_STATE = "loading"
    print(f"[scene_server] Restoring snapshot {snap_id}: scheduling load of {scene_path}")
    # Нельзя блокировать импорт: откладываем открытие сцены на event loop Kit.
    _schedule(_load_snapshot_async(snap_id, scene_path))


def _schedule(coro):
    """
    Поставить корутину на цикл событий Kit.
    На этапе --exec приложение ещё стартует, поэтому предпочитаем
    omni.kit.async_engine (штатный планировщик Kit) и падаем обратно
    на asyncio, если расширение недоступно.
    """
    try:
        import omni.kit.async_engine

        omni.kit.async_engine.run_coroutine(coro)
    except Exception:  # noqa: BLE001
        asyncio.ensure_future(coro)


# ─── Модели ───────────────────────────────────────────────────────────────────


class LoadRequest(BaseModel):
    scene_path: str


class ExportRequest(BaseModel):
    export_path: str


class ScriptRequest(BaseModel):
    script_path: str


class UploadedScriptRequest(BaseModel):
    source: str
    filename: str = "script.py"


# ─── Эндпоинты (привязаны к созданному router) ────────────────────────────────


@router.post("/scene/load")
async def load_scene(req: LoadRequest):
    """Загрузить USD-сцену без перезапуска симулятора."""
    try:
        await _open_stage(req.scene_path)
        return {"status": "ok", "stage": req.scene_path}
    except Exception as e:  # noqa: BLE001
        return {"status": "error", "detail": str(e)}


@router.post("/scene/reset")
async def reset_scene():
    """Перезагрузить текущую сцену из её файла."""
    try:
        url = omni.usd.get_context().get_stage_url()
        if not url:
            return {"status": "error", "detail": "no stage loaded"}
        await _open_stage(url)
        return {"status": "ok", "stage": url}
    except Exception as e:  # noqa: BLE001
        return {"status": "error", "detail": str(e)}


@router.post("/scene/export")
async def export_scene(req: ExportRequest):
    """
    Экспортировать текущую USD-сцену в файл.
    Используется менеджером при сохранении снапшота.
    export_path должен быть в /snapshots/... (shared volume).
    """
    try:
        os.makedirs(os.path.dirname(req.export_path), exist_ok=True)
        stage = omni.usd.get_context().get_stage()
        if not stage:
            return {"status": "error", "detail": "no stage loaded"}
        ok = stage.Export(req.export_path)
        return {"status": "ok" if ok else "error", "path": req.export_path}
    except Exception as e:  # noqa: BLE001
        return {"status": "error", "detail": str(e)}


@router.post("/script/exec")
async def exec_script(req: ScriptRequest):
    return await _execute_script(SimpleNamespace(source=None, script_path=req.script_path, filename="script.py"))


@router.post("/script/upload")
async def upload_script(req: UploadedScriptRequest):
    return await _execute_script(SimpleNamespace(source=req.source, script_path=None, filename=req.filename))


async def _execute_script(req):
    """Выполнить файл или загруженный код в текущем процессе Isaac Sim."""
    for key, previous in list(_SCRIPT_RUNS.items()):
        if len(_SCRIPT_RUNS) < 32:
            break
        if not previous["_tasks"]:
            del _SCRIPT_RUNS[key]
    if len(_SCRIPT_RUNS) >= 32:
        return JSONResponse({"error": "too many active script runs"}, status_code=409)
    source, path = req.source, req.script_path
    if (source is None) == (path is None):
        return JSONResponse({"error": "provide source or script_path"}, status_code=400)
    try:
        if source is not None:
            name = req.filename
            if (not name.lower().endswith(".py") or len(name.encode("utf-8")) > 255
                    or any(ord(c) < 32 or ord(c) == 127 for c in name)
                    or "/" in name or "\\" in name or not source):
                return JSONResponse({"error": "invalid Python file"}, status_code=400)
            if len(source.encode("utf-8")) > 1048576:
                return JSONResponse({"error": "script exceeds 1 MiB"}, status_code=413)
            directory = tempfile.mkdtemp(prefix="aura-script-")
            path = os.path.join(directory, name)
            with open(path, "w", encoding="utf-8") as file:
                file.write(source)
        else:
            with open(path, "r", encoding="utf-8-sig") as file:
                source = file.read()
    except Exception as error:  # noqa: BLE001
        return {"status": "error" if req.source is None else "failed", "detail": str(error), "stdout": "", "stderr": ""}
    run_id = secrets.token_hex(8)
    run = {"run_id": run_id, "status": "running", "script": path,
           "stdout": "", "stderr": "", "detail": "", "_tasks": set()}
    _SCRIPT_RUNS[run_id] = run
    stdout, stderr = _ScriptOutput(sys.stdout), _ScriptOutput(sys.stderr)
    before = asyncio.all_tasks()
    previous_argv = sys.argv
    try:
        sys.argv = [path]
        namespace = {"__name__": "__main__", "__file__": path, "__package__": None, "omni": omni}
        with contextlib.redirect_stdout(stdout), contextlib.redirect_stderr(stderr):
            exec(compile(source.lstrip("\ufeff"), path, "exec"), namespace, namespace)
    except (Exception, SystemExit) as error:
        run["status"] = "failed"
        run["detail"] = "".join(traceback.format_exception(type(error), error, error.__traceback__))[-8192:]
    finally:
        sys.argv = previous_argv
        run["stdout"], run["stderr"] = stdout.value(), stderr.value()
        run["_tasks"] = asyncio.all_tasks() - before
        for task in run["_tasks"]:
            task.add_done_callback(lambda finished, record=run: _script_task_done(record, finished))
    if not run["_tasks"] and run["status"] != "failed":
        run["status"] = "completed"
    result = _script_result(run)
    if req.source is None:
        result["run_status"] = result["status"]
        result["status"] = "error" if result["status"] == "failed" else "ok"
    return result


_SCRIPT_RUNS = {}


class _ScriptOutput:
    """Ограниченный вывод прямого exec; фоновые задачи пишут в лог Sim."""
    encoding = "utf-8"
    errors = "replace"

    def __init__(self, target):
        self.target = target
        self.data = bytearray()
        self.truncated = False

    def write(self, text):
        self.target.write(text)
        encoded = text.encode("utf-8", errors="replace")
        remaining = 65536 - len(self.data)
        self.data.extend(encoded[:remaining])
        self.truncated |= len(encoded) > remaining
        return len(text)

    def flush(self):
        self.target.flush()

    def isatty(self):
        return False

    def writable(self):
        return True

    def fileno(self):
        raise OSError("captured script output has no file descriptor")

    def value(self):
        return self.data.decode("utf-8", errors="replace") + ("\n[output truncated]" if self.truncated else "")


def _script_result(run):
    return {key: value for key, value in run.items() if not key.startswith("_")}


def _script_task_done(run, task):
    run["_tasks"].discard(task)
    error = None if task.cancelled() else task.exception()
    if task.cancelled() or error is not None:
        run["status"] = "failed"
        run["detail"] = "task cancelled" if task.cancelled() else "".join(
            traceback.format_exception(type(error), error, error.__traceback__))[-8192:]
    if not run["_tasks"] and run["status"] != "failed":
        run["status"] = "completed"


@router.get("/script/runs/{run_id}")
async def script_run_status(run_id: str):
    run = _SCRIPT_RUNS.get(run_id)
    if run is None:
        return JSONResponse({"error": "script run not found"}, status_code=404)
    return _script_result(run)


@router.get("/aura/health")
async def health():
    """Healthcheck для менеджера и мониторинга."""
    ctx = omni.usd.get_context()
    stage = ctx.get_stage()
    return {
        "status": "error" if SNAPSHOT_STATE == "failed" else (
            "ok" if stage is not None and SNAPSHOT_STATE != "loading" else "starting"
        ),
        "stage": ctx.get_stage_url() if stage is not None else None,
        "snapshot_id": SNAPSHOT_ID,
        "restore_status": SNAPSHOT_STATE,
        "reason": SNAPSHOT_ERROR,
        "timestamp": time.time(),
    }


@router.get("/aura/ready")
async def ready():
    # HTTP-probe kubelet не читает JSON. Префикс /aura/ отделяет маршруты
    # сцены от встроенных health-обработчиков Kit, отвечающих строкой "OK".
    payload = await health()
    return JSONResponse(content=payload, status_code=200 if payload["status"] == "ok" else 503)


@router.get("/info")
async def info():
    ctx = omni.usd.get_context()
    return {
        "hostname": platform.node(),
        "isaac_sim": "5.1.0",
        "stage": ctx.get_stage_url(),
        "snapshot_id": SNAPSHOT_ID,
    }


# ─── Стриминг ────────────────────────────────────────────────────────────────
# Isaac Sim держит одного клиента стриминга на инстанс. Если клиент отключился
# некорректно, сервер может продолжать считать сессию занятой, и новые
# подключения получают «No offer is received from remote». Перезапуск
# расширения WebRTC освобождает сессию без перезапуска всего приложения.
# Настройки (порт, publicEndpointAddress) хранятся в carb.settings и
# переживают перезапуск расширения.


def _livestream_extensions():
    em = omni.kit.app.get_app().get_extension_manager()
    result = []
    for ext in em.get_extensions():
        ext_id = ext.get("id", "")
        name = ext.get("name") or ext_id.split("-")[0]
        if "livestream" not in ext_id:
            continue
        result.append({"id": ext_id, "name": name, "enabled": bool(em.is_extension_enabled(name))})
    return result


async def _next_frames(count: int):
    app = omni.kit.app.get_app()
    next_update = getattr(app, "next_update_async", None)
    for _ in range(count):
        if next_update is not None:
            await next_update()
        else:
            await asyncio.sleep(0.05)


@router.get("/stream/status")
async def stream_status():
    settings = carb.settings.get_settings()
    return {
        "extensions": _livestream_extensions(),
        "settings": {
            "port": settings.get("/app/livestream/port"),
            "publicEndpointAddress": settings.get("/app/livestream/publicEndpointAddress"),
        },
    }


@router.post("/stream/reset")
async def stream_reset():
    """Перезапустить включённые расширения WebRTC-стриминга."""
    try:
        em = omni.kit.app.get_app().get_extension_manager()
        targets = [e["name"] for e in _livestream_extensions() if e["enabled"] and "webrtc" in e["name"]]
        if not targets:
            return {"status": "error", "detail": "no enabled webrtc livestream extension",
                    "extensions": _livestream_extensions()}
        for name in targets:
            em.set_extension_enabled_immediate(name, False)
        await _next_frames(5)
        for name in targets:
            em.set_extension_enabled_immediate(name, True)
        await _next_frames(5)
        print(f"[scene_server] Stream reset: {targets}")
        return {"status": "ok", "restarted": targets, "extensions": _livestream_extensions()}
    except Exception as e:  # noqa: BLE001
        return {"status": "error", "detail": str(e)}


# ─── Запуск ───────────────────────────────────────────────────────────────────

def _fingerprint():
    """
    Отпечаток этого файла. Менеджер печатает такой же при инжекте скрипта в
    контейнер, поэтому по логам видно, какая версия исполняется внутри
    Isaac Sim: инстанс монтирует каталог скриптов с ноды, и содержимое там
    может отличаться от того, что лежит у менеджера.
    """
    try:
        with open(__file__, "rb") as f:
            return hashlib.sha256(f.read()).hexdigest()[:12]
    except Exception:  # noqa: BLE001
        return "unknown"


print(f"[scene_server] Starting, script sha256={_fingerprint()}")
print("[scene_server] Registering omni.services endpoints...")

# Роутер регистрируем ДО восстановления снапшота: иначе любая ошибка загрузки
# сцены оставляет инстанс вообще без HTTP-эндпоинтов (включая /aura/health).
svc.register_router(router)

try:
    _load_snapshot_on_start()
except Exception as e:  # noqa: BLE001
    SNAPSHOT_STATE, SNAPSHOT_ERROR = "failed", str(e)
    print(f"[scene_server] Snapshot restore failed: {e}")

print(
    "[scene_server] Ready: /scene/load | /scene/reset | /scene/export | /script/exec | /aura/health | /info"
    " | /aura/ready | /stream/status | /stream/reset"
)
