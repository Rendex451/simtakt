"""
Тесты scene_server.py на заглушках omni/carb.

scene_server.py исполняется внутри процесса Isaac Sim (isaac-sim --exec ...),
где есть omni, carb и pydantic. Здесь их нет, поэтому модули подменяются
заглушками в sys.modules, а сам скрипт загружается из файла.

Проверяется главное свойство скрипта: он регистрирует HTTP-эндпоинты на уровне
модуля, и любая ошибка восстановления снапшота не должна этому мешать —
иначе инстанс поднимается вообще без API, включая /aura/health.

Запуск: pytest scripts/test_scene_server.py
"""

import hashlib
import importlib.util
import os
import sys
import types
from pathlib import Path
from unittest import mock

import pytest

SCENE_SERVER = Path(__file__).with_name("scene_server.py")


class FakeRouter:
    """Замена ServiceAPIRouter: запоминает зарегистрированные маршруты."""

    def __init__(self):
        self.routes = {}

    def _register(self, method, path):
        def decorator(fn):
            self.routes[(method, path)] = fn
            return fn

        return decorator

    def post(self, path):
        return self._register("POST", path)

    def get(self, path):
        return self._register("GET", path)


class FakeSettings:
    def __init__(self, values=None, raises=False):
        self.values = values or {}
        self.raises = raises
        self.queried = []

    def get_as_string(self, path):
        self.queried.append(path)
        if self.raises:
            raise RuntimeError("settings backend unavailable")
        return self.values.get(path, "")

    def get(self, path):
        return self.values.get(path)

    def get_as_bool(self, path):
        return bool(self.values.get(path, False))


class FakeExtensionManager:
    """Замена менеджера расширений Kit: хранит включённость и журнал вызовов."""

    def __init__(self, extensions, fail_on=None):
        # extensions: {ext_id: enabled}
        self.extensions = dict(extensions)
        self.calls = []
        self.fail_on = fail_on

    @staticmethod
    def _name(ext_id):
        return ext_id.split("-")[0]

    def get_extensions(self):
        return [{"id": ext_id, "name": self._name(ext_id)} for ext_id in self.extensions]

    def is_extension_enabled(self, name):
        return any(self._name(i) == name and on for i, on in self.extensions.items())

    def set_extension_enabled_immediate(self, name, enabled):
        if self.fail_on == name:
            raise RuntimeError(f"cannot toggle {name}")
        self.calls.append((name, enabled))
        for ext_id in self.extensions:
            if self._name(ext_id) == name:
                self.extensions[ext_id] = enabled


class Harness:
    """Собранные заглушки, доступные тесту после загрузки модуля."""

    def __init__(self, settings, extensions=None):
        self.settings = settings
        self.registered_routers = []
        self.scheduled = []
        self.extensions = extensions or FakeExtensionManager({})


def _build_modules(harness):
    """Готовит минимальный набор модулей, который импортирует scene_server."""
    mods = {}

    carb = types.ModuleType("carb")
    carb_settings = types.ModuleType("carb.settings")
    carb_settings.get_settings = lambda: harness.settings
    carb.settings = carb_settings
    mods["carb"] = carb
    mods["carb.settings"] = carb_settings

    omni = types.ModuleType("omni")
    kit = types.ModuleType("omni.kit")
    app_mod = types.ModuleType("omni.kit.app")

    # У настоящего IApp нет get_settings — обращение к нему и было тем самым
    # AttributeError, который ронял скрипт до регистрации эндпоинтов.
    class FakeApp:
        async def next_update_async(self):
            return None

        def get_extension_manager(self):
            return harness.extensions

    app_mod.get_app = lambda: FakeApp()

    async_engine = types.ModuleType("omni.kit.async_engine")

    def run_coroutine(coro):
        harness.scheduled.append(coro)
        coro.close()  # тест не крутит event loop, корутину надо закрыть

    async_engine.run_coroutine = run_coroutine

    usd = types.ModuleType("omni.usd")

    class FakeContext:
        def get_stage(self):
            return None

        def get_stage_url(self):
            return None

        async def open_stage_async(self, path):
            return True, ""

    usd.get_context = lambda: FakeContext()

    services = types.ModuleType("omni.services")
    core = types.ModuleType("omni.services.core")
    main = types.ModuleType("omni.services.core.main")
    main.register_router = harness.registered_routers.append
    routers = types.ModuleType("omni.services.core.routers")
    routers.ServiceAPIRouter = FakeRouter

    core.main = main
    core.routers = routers
    services.core = core
    kit.app = app_mod
    kit.async_engine = async_engine
    omni.kit = kit
    omni.usd = usd
    omni.services = services

    mods.update({
        "omni": omni,
        "omni.kit": kit,
        "omni.kit.app": app_mod,
        "omni.kit.async_engine": async_engine,
        "omni.usd": usd,
        "omni.services": services,
        "omni.services.core": core,
        "omni.services.core.main": main,
        "omni.services.core.routers": routers,
    })

    pydantic = types.ModuleType("pydantic")

    class BaseModel:
        pass

    pydantic.BaseModel = BaseModel
    mods["pydantic"] = pydantic

    responses = types.ModuleType("fastapi.responses")

    class JSONResponse:
        def __init__(self, content, status_code=200):
            self.content, self.status_code = content, status_code

    responses.JSONResponse = JSONResponse
    fastapi = types.ModuleType("fastapi")
    fastapi.responses = responses
    mods["fastapi"] = fastapi
    mods["fastapi.responses"] = responses

    return mods


def load_scene_server(snapshot_id="", scene_exists=False, settings_raise=False, settings=None, extensions=None):
    """Импортирует scene_server.py с подменёнными зависимостями."""
    values = {"/aura/snapshotId": snapshot_id} if snapshot_id else {}
    values.update(settings or {})
    harness = Harness(FakeSettings(values, raises=settings_raise), extensions)

    real_exists = os.path.exists

    def fake_exists(path):
        if str(path).startswith("/snapshots/"):
            return scene_exists
        return real_exists(path)

    spec = importlib.util.spec_from_file_location("scene_server_under_test", SCENE_SERVER)
    module = importlib.util.module_from_spec(spec)

    with mock.patch.dict(sys.modules, _build_modules(harness)), \
            mock.patch("os.path.exists", fake_exists):
        spec.loader.exec_module(module)

    return module, harness


@pytest.fixture
def clean_modules():
    yield
    sys.modules.pop("scene_server_under_test", None)


def test_registers_all_endpoints(clean_modules):
    module, harness = load_scene_server()

    assert len(harness.registered_routers) == 1, "роутер должен регистрироваться ровно один раз"
    router = harness.registered_routers[0]

    assert set(router.routes) == {
        ("POST", "/scene/load"),
        ("POST", "/scene/reset"),
        ("POST", "/scene/export"),
        ("POST", "/script/exec"),
        ("POST", "/script/upload"),
        ("GET", "/script/runs/{run_id}"),
        ("GET", "/aura/health"),
        ("GET", "/aura/ready"),
        ("GET", "/info"),
        ("GET", "/stream/status"),
        ("POST", "/stream/reset"),
    }
    assert module.SNAPSHOT_ID is None


def test_reads_snapshot_id_from_carb_settings(clean_modules):
    module, harness = load_scene_server(snapshot_id="a1b2c3", scene_exists=True)

    assert harness.settings.queried == ["/aura/snapshotId"]
    assert module.SNAPSHOT_ID == "a1b2c3"
    assert len(harness.scheduled) == 1, "загрузка сцены снапшота должна быть запланирована"


def test_missing_scene_file_starts_fresh(clean_modules):
    module, harness = load_scene_server(snapshot_id="a1b2c3", scene_exists=False)

    assert module.SNAPSHOT_ID == "a1b2c3"
    assert harness.scheduled == [], "без файла сцены грузить нечего"
    assert len(harness.registered_routers) == 1
    assert module.SNAPSHOT_STATE == "config_only"


def test_endpoints_survive_a_broken_snapshot_restore(clean_modules):
    """Регрессия: падение восстановления снапшота не должно уносить с собой API."""
    import asyncio

    module, harness = load_scene_server(snapshot_id="a1b2c3", settings_raise=True)

    assert len(harness.registered_routers) == 1, "эндпоинты должны быть зарегистрированы"
    assert set(harness.registered_routers[0].routes) >= {("GET", "/aura/health")}
    assert module.SNAPSHOT_ID is None
    assert module.SNAPSHOT_STATE == "failed"
    assert asyncio.run(module.ready()).status_code == 503


def test_health_reports_starting_without_stage(clean_modules):
    import asyncio

    _, harness = load_scene_server()
    health = harness.registered_routers[0].routes[("GET", "/aura/health")]

    payload = asyncio.run(health())
    assert payload["status"] == "starting"
    assert payload["stage"] is None
    assert payload["snapshot_id"] is None


def test_health_routes_do_not_shadow_kit_endpoints(clean_modules):
    import asyncio

    _, harness = load_scene_server()
    routes = harness.registered_routers[0].routes
    assert ("GET", "/health") not in routes
    assert ("GET", "/ready") not in routes
    payload = asyncio.run(routes[("GET", "/aura/health")]())
    assert isinstance(payload, dict)
    assert payload["status"] == "starting"
    response = asyncio.run(routes[("GET", "/aura/ready")]())
    assert response.status_code == 503
    assert response.content["status"] == "starting"


@pytest.mark.parametrize("operation", ["load", "reset"])
@pytest.mark.parametrize("result", [(True, ""), (False, "cannot open USD"), RuntimeError("USD error")])
def test_scene_open_result(clean_modules, operation, result):
    import asyncio

    module, _ = load_scene_server()
    ctx = mock.Mock()
    ctx.get_stage_url.return_value = "/scene.usd"
    ctx.open_stage_async = mock.AsyncMock()
    if isinstance(result, Exception):
        ctx.open_stage_async.side_effect = result
    else:
        ctx.open_stage_async.return_value = result
    with mock.patch.object(module.omni.usd, "get_context", return_value=ctx):
        if operation == "load":
            payload = asyncio.run(module.load_scene(types.SimpleNamespace(scene_path="/scene.usd")))
        else:
            payload = asyncio.run(module.reset_scene())
    success = not isinstance(result, Exception) and result[0]
    assert payload["status"] == ("ok" if success else "error")
    if not success:
        assert payload["detail"]


@pytest.mark.parametrize("state,stage_present,expected", [
    ("none", False, 503),
    ("none", True, 200),
    ("config_only", True, 200),
    ("loading", True, 503),
    ("failed", True, 503),
    ("loaded", True, 200),
])
def test_readiness_checks_restore_state(clean_modules, state, stage_present, expected):
    import asyncio

    module, _ = load_scene_server()
    module.SNAPSHOT_STATE = state
    ctx = mock.Mock()
    ctx.get_stage.return_value = object() if stage_present else None
    ctx.get_stage_url.return_value = "/scene.usd"
    with mock.patch.object(module.omni.usd, "get_context", return_value=ctx):
        response = asyncio.run(module.ready())
    assert response.status_code == expected
    assert response.content["restore_status"] == state


def test_missing_required_snapshot_scene_is_not_ready(clean_modules):
    import asyncio

    module, _ = load_scene_server(snapshot_id="lost", settings={"/aura/snapshotHasScene": True})
    assert module.SNAPSHOT_STATE == "failed"
    assert "missing" in module.SNAPSHOT_ERROR
    assert asyncio.run(module.ready()).status_code == 503


@pytest.mark.parametrize("result", [(True, ""), (False, "cannot open USD"), RuntimeError("USD error")])
def test_snapshot_restore_result(clean_modules, result, capsys):
    import asyncio

    module, _ = load_scene_server(snapshot_id="saved", scene_exists=True)
    capsys.readouterr()
    ctx = mock.Mock()
    ctx.get_stage.return_value = object()
    ctx.get_stage_url.return_value = "/snapshots/saved/scene.usd"
    ctx.open_stage_async = mock.AsyncMock()
    if isinstance(result, Exception):
        ctx.open_stage_async.side_effect = result
    else:
        ctx.open_stage_async.return_value = result
    with mock.patch.object(module.omni.usd, "get_context", return_value=ctx):
        # Даже уже открытая стартовая сцена не делает восстановление готовым.
        assert asyncio.run(module.ready()).status_code == 503
        asyncio.run(module._load_snapshot_async("saved", "/snapshots/saved/scene.usd"))
        response = asyncio.run(module.ready())
    success = not isinstance(result, Exception) and result[0]
    assert response.status_code == (200 if success else 503)
    assert module.SNAPSHOT_STATE == ("loaded" if success else "failed")
    assert ("scene loaded:" in capsys.readouterr().out) == success
    if not success:
        assert module.SNAPSHOT_ERROR


def test_prints_its_own_fingerprint(clean_modules, capsys):
    """Отпечаток печатается до всего остального: его отсутствие в логах
    инстанса означает, что исполняется другая версия скрипта."""
    module, _ = load_scene_server()

    out = capsys.readouterr().out
    assert "script sha256=" in out

    expected = hashlib.sha256(SCENE_SERVER.read_bytes()).hexdigest()[:12]
    assert expected in out
    assert module._fingerprint() == expected
    assert module.SCENE_SERVER_SHA256 == hashlib.sha256(SCENE_SERVER.read_bytes()).hexdigest()


# Расширения стриминга Isaac Sim 5.1 в режиме headless.
STREAMING = {
    "omni.kit.livestream.webrtc-7.0.0": True,
    "omni.kit.livestream.core-7.0.0": True,
    "omni.kit.livestream.messaging-1.0.0": False,
    "omni.kit.window.title-1.1.7": True,
}


def route(harness, method, path):
    return harness.registered_routers[0].routes[(method, path)]


def test_stream_status(clean_modules):
    import asyncio

    _, harness = load_scene_server(
        settings={"/app/livestream/port": 49100, "/app/livestream/publicEndpointAddress": "10.142.1.21"},
        extensions=FakeExtensionManager(STREAMING),
    )
    payload = asyncio.run(route(harness, "GET", "/stream/status")())

    assert payload["settings"] == {"port": 49100, "publicEndpointAddress": "10.142.1.21"}
    names = {e["name"]: e["enabled"] for e in payload["extensions"]}
    assert names == {
        "omni.kit.livestream.webrtc": True,
        "omni.kit.livestream.core": True,
        "omni.kit.livestream.messaging": False,
    }, "в статус попадают только расширения стриминга"


def test_stream_reset_restarts_enabled_webrtc(clean_modules):
    import asyncio

    em = FakeExtensionManager(STREAMING)
    _, harness = load_scene_server(extensions=em)
    payload = asyncio.run(route(harness, "POST", "/stream/reset")())

    assert payload["status"] == "ok"
    assert payload["restarted"] == ["omni.kit.livestream.webrtc"]
    assert em.calls == [
        ("omni.kit.livestream.webrtc", False),
        ("omni.kit.livestream.webrtc", True),
    ], "расширение выключается и включается снова; core и messaging не трогаются"
    assert em.extensions["omni.kit.livestream.webrtc-7.0.0"] is True


def test_stream_reset_without_webrtc(clean_modules):
    import asyncio

    em = FakeExtensionManager({"omni.kit.livestream.webrtc-7.0.0": False, "omni.kit.livestream.core-7.0.0": True})
    _, harness = load_scene_server(extensions=em)
    payload = asyncio.run(route(harness, "POST", "/stream/reset")())

    assert payload["status"] == "error"
    assert "no enabled webrtc" in payload["detail"]
    assert em.calls == [], "выключенное расширение не включается сбросом"


def test_stream_reset_reports_errors(clean_modules):
    import asyncio

    em = FakeExtensionManager(STREAMING, fail_on="omni.kit.livestream.webrtc")
    _, harness = load_scene_server(extensions=em)
    payload = asyncio.run(route(harness, "POST", "/stream/reset")())

    assert payload["status"] == "error"
    assert "cannot toggle" in payload["detail"]
