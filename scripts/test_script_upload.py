"""Выполнение загруженных скриптов в заглушках scene_server, без Isaac Sim."""
import asyncio
from pathlib import Path
import shutil
import sys
import types

import pytest

from test_scene_server import load_scene_server


@pytest.fixture
def server():
    module, _ = load_scene_server()
    yield module
    for record in module._SCRIPT_RUNS.values():
        directory = Path(record["script"]).parent
        if directory.name.startswith("aura-script-"):
            shutil.rmtree(directory)
    sys.modules.pop("scene_server_under_test", None)


def request(source=None, script_path=None, filename="demo.py"):
    return types.SimpleNamespace(source=source, script_path=script_path, filename=filename)


def test_uploaded_main_file_and_function_globals(server):
    source = '''from pathlib import Path
VALUE = 42
def answer():
    return VALUE
if __name__ == "__main__":
    print(answer(), Path(__file__).is_file(), __package__)
'''
    old_stdout, old_stderr, old_argv = sys.stdout, sys.stderr, sys.argv
    result = asyncio.run(server._execute_script(request(source)))
    assert result["status"] == "completed"
    assert result["stdout"] == "42 True None\n"
    assert Path(result["script"]).read_text() == source
    assert sys.stdout is old_stdout and sys.stderr is old_stderr
    assert sys.argv is old_argv
    polled = asyncio.run(server.script_run_status(result["run_id"]))
    assert polled == result


@pytest.mark.parametrize("source,error", [
    ("print('before'); raise RuntimeError('broken')", "RuntimeError: broken"),
    ("this is not valid Python!!!", "SyntaxError"),
    ("raise SystemExit(2)", "SystemExit: 2"),
])
def test_python_errors_are_reported_without_stopping_server(server, source, error):
    result = asyncio.run(server._execute_script(request(source)))
    assert result["status"] == "failed" and error in result["detail"]
    assert asyncio.run(server._execute_script(request("print('still running')")))["status"] == "completed"


def test_async_startup_failure_and_completion(server):
    async def scenario():
        result = await server._execute_script(request('''import asyncio
async def startup():
    await asyncio.sleep(0)
    raise RuntimeError("async failure")
asyncio.ensure_future(startup())
'''))
        assert result["status"] == "running"
        for _ in range(5):
            await asyncio.sleep(0)
        result = await server.script_run_status(result["run_id"])
        assert result["status"] == "failed" and "async failure" in result["detail"]
        success = await server._execute_script(request("import asyncio\nasyncio.ensure_future(asyncio.sleep(0))"))
        for _ in range(5):
            await asyncio.sleep(0)
        assert (await server.script_run_status(success["run_id"]))["status"] == "completed"
    asyncio.run(scenario())


def test_output_is_bounded_and_legacy_path_runs_main(server, tmp_path):
    script = tmp_path / "legacy.py"
    script.write_text('if __name__ == "__main__":\n    print("legacy")\n')
    result = asyncio.run(server._execute_script(request(script_path=str(script))))
    assert result["status"] == "ok" and result["stdout"] == "legacy\n"
    result = asyncio.run(server._execute_script(request("print('x' * 100000)\nimport sys\nprint('oops', file=sys.stderr)")))
    assert len(result["stdout"]) < 66000 and "[output truncated]" in result["stdout"]
    assert result["stderr"] == "oops\n"


@pytest.mark.parametrize("req,status", [
    (request(), 400), (request("print(1)", "/some.py"), 400),
    (request("print(1)", filename="../test.py"), 400),
    (request("print(1)", filename="bad\\test.py"), 400),
    (request("print(1)", filename="demo.txt"), 400),
    (request(""), 400), (request("x" * 1048577), 413),
])
def test_invalid_uploads(server, req, status):
    result = asyncio.run(server._execute_script(req))
    assert result.status_code == status


def test_unknown_run_and_active_limit(server):
    assert asyncio.run(server.script_run_status("unknown")).status_code == 404
    for i in range(32):
        server._SCRIPT_RUNS[str(i)] = {"status": "running", "_tasks": {object()}, "script": "/not-an-upload.py"}
    assert asyncio.run(server._execute_script(request("print(1)"))).status_code == 409
    server._SCRIPT_RUNS.clear()
