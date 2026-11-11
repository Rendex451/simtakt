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
  GET  /aura/health       — доступность API и состояние сцены
  GET  /aura/ready        — готовность сцены (200 или 503)
  GET  /info              — метаданные инстанса
  GET  /stream/status     — расширения стриминга и их настройки
  POST /stream/reset      — перезапустить расширение WebRTC-стриминга
                            (освободить «залипшую» сессию без перезапуска Isaac Sim)
"""

import asyncio
import hashlib
import os
import platform
import time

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
    """
    Выполнить Python-скрипт в контексте Isaac Sim.
    Используется CI/CD для деплоя без перезапуска.
    """
    try:
        with open(req.script_path, "r") as f:
            code = f.read()
        exec(compile(code, req.script_path, "exec"), {"omni": omni})
        return {"status": "ok", "script": req.script_path}
    except Exception as e:  # noqa: BLE001
        return {"status": "error", "detail": str(e)}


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
