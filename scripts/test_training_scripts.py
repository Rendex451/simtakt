"""Проверки exec и протокола выгрузки без Isaac Sim и кластера."""
import ctypes.util
import json
import os
from pathlib import Path
import signal
import subprocess
import sys
import time

import pytest

SCRIPTS = Path(__file__).parent
EXAMPLE = SCRIPTS.parent / "examples/jobs/checkpoint/train.py"


def wait_for(predicate, timeout=5):
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        if predicate():
            return
        time.sleep(0.02)
    pytest.fail("timed out waiting for subprocess")


def clean_process(process):
    if process.poll() is None:
        os.killpg(process.pid, signal.SIGKILL)
    process.communicate(timeout=5)


FAKE_RCLONE = r'''
import json, os, pathlib, shutil, sys, time
args = sys.argv[1:]
root = pathlib.Path(os.environ['FAKE_STORE'])
with (root/'calls').open('a') as f:
    f.write(json.dumps(args)+'\n')
mode = os.environ.get('FAKE_MODE','')
if args[0] == 'copy':
    if mode == 'fail-copy': sys.exit(1)
    if mode == 'slow-copy':
        (root/'entered').touch()
        deadline = time.monotonic()+5
        while not (root/'release').exists():
            if time.monotonic()>deadline: sys.exit(2)
            time.sleep(.02)
    if '--exclude' not in args or '/.aura/**' not in args: sys.exit(3)
    source = pathlib.Path(args[1])
    dest = root/args[2].removeprefix('s3:')
    dest.mkdir(parents=True,exist_ok=True)
    for p in source.rglob('*'):
        rel = p.relative_to(source)
        if rel.parts[0] == '.aura': continue
        if p.is_file():
            (dest/rel).parent.mkdir(parents=True,exist_ok=True)
            shutil.copyfile(p,dest/rel)
    (root/'copied').touch()
elif args[0] == 'rcat':
    if mode == 'fail-marker': sys.exit(1)
    dest = root/args[1].removeprefix('s3:')
    dest.parent.mkdir(parents=True,exist_ok=True)
    dest.write_bytes(sys.stdin.buffer.read())
else:
    sys.exit(4)
'''


def start_upload(tmp_path, mode=""):
    bindir, output, store = (tmp_path / name for name in ("bin", "output", "store"))
    for p in (bindir, output, store):
        p.mkdir()
    (output / "checkpoint.json").write_text('{"step":7}')
    (output / ".aura").mkdir()
    (output / ".aura/complete.json").write_text('fake user marker')
    fake = bindir / "rclone"
    fake.write_text(f"#!{sys.executable}\n" + FAKE_RCLONE)
    fake.chmod(0o755)
    env = dict(os.environ, PATH=f"{bindir}:{os.environ['PATH']}", AURA_JOB_ID="deadbeef", AURA_POD_UID="pod-uid", AURA_OUTPUT_DIR=str(output), AURA_UPLOAD_READY_FILE=str(tmp_path / "ready"), FAKE_STORE=str(store), FAKE_MODE=mode)
    process = subprocess.Popen(["/bin/sh", str(SCRIPTS / "train-upload")], env=env, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True, start_new_session=True)
    return process, store


@pytest.mark.parametrize("mode,expected", [("", 0), ("fail-copy", 1), ("fail-marker", 1)])
def test_upload_marker_only_after_final_success(tmp_path, mode, expected):
    process, store = start_upload(tmp_path, mode)
    try:
        wait_for(lambda: (store / "calls").exists())
        assert (tmp_path / "ready").exists()
        assert not (store / "runs/deadbeef/.aura/complete.json").exists()
        process.terminate()
        stdout, stderr = process.communicate(timeout=10)
        assert process.returncode == expected, (stdout, stderr)
        marker = store / "runs/deadbeef/.aura/complete.json"
        if expected == 0:
            assert json.loads(marker.read_text()) == {"version": 1, "job_id": "deadbeef", "pod_uid": "pod-uid"}
            assert json.loads((store / "runs/deadbeef/checkpoint.json").read_text()) == {"step": 7}
        else:
            assert not marker.exists()
    finally:
        clean_process(process)


def test_term_during_copy_waits_before_final_upload(tmp_path):
    process, store = start_upload(tmp_path, "slow-copy")
    try:
        wait_for(lambda: (store / "entered").exists())
        process.terminate()
        time.sleep(.1)
        assert process.poll() is None
        assert len((store / "calls").read_text().splitlines()) == 1
        (store / "release").touch()
        stdout, stderr = process.communicate(timeout=10)
        assert process.returncode == 0, (stdout, stderr)
        calls = [json.loads(line) for line in (store / "calls").read_text().splitlines()]
        assert [call[0] for call in calls] == ["copy", "copy", "rcat"]
    finally:
        clean_process(process)


@pytest.mark.parametrize("job_id,pod_uid,interval", [("../bad", "pod", "30"), ("deadbeef", "../pod", "30"), ("deadbeef", "pod", "0")])
def test_upload_rejects_unsafe_identifiers(job_id, pod_uid, interval):
    env = dict(os.environ, AURA_JOB_ID=job_id, AURA_POD_UID=pod_uid, AURA_UPLOAD_INTERVAL_SECONDS=interval)
    result = subprocess.run(["/bin/sh", str(SCRIPTS / "train-upload")], env=env, capture_output=True, timeout=5)
    assert result.returncode == 2


def fake_isaac_root(tmp_path):
    root = tmp_path / "isaac"
    (root / "kit/python/bin").mkdir(parents=True)
    (root / "setup_python_env.sh").write_text('export AURA_TEST_SETUP=loaded\n')
    (root / "kit/python/bin/python3").symlink_to(sys.executable)
    candidates = [Path(p) for p in ("/lib/x86_64-linux-gnu/libc.so.6", "/usr/lib/libc.so.6", "/lib64/libc.so.6")]
    libc = next((p for p in candidates if p.exists()), None)
    if libc is None:
        pytest.skip(f"libc preload fixture unavailable ({ctypes.util.find_library('c')})")
    (root / "kit/libcarb.so").symlink_to(libc)
    return root


def test_python_wrapper_exec_and_arguments(tmp_path):
    root = fake_isaac_root(tmp_path)
    code = 'import json,os,sys; print(json.dumps({"pid":os.getpid(),"args":sys.argv[1:],"setup":os.environ["AURA_TEST_SETUP"],"resource":os.environ["RESOURCE_NAME"]}))'
    env = dict(os.environ, AURA_ISAAC_SIM_ROOT=str(root))
    process = subprocess.Popen(["/bin/bash", str(SCRIPTS / "python"), "-c", code, "arg with spaces", "'quoted'"], env=env, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
    stdout, stderr = process.communicate(timeout=5)
    assert process.returncode == 0, stderr
    payload = json.loads(stdout)
    assert payload == {"pid": process.pid, "args": ["arg with spaces", "'quoted'"], "setup": "loaded", "resource": "IsaacSim"}


def test_python_wrapper_delivers_term_and_checkpoint_can_resume(tmp_path):
    root = fake_isaac_root(tmp_path)
    output = tmp_path / "output"
    env = dict(os.environ, AURA_ISAAC_SIM_ROOT=str(root), AURA_OUTPUT_DIR=str(output), AURA_JOB_ID="deadbeef")
    process = subprocess.Popen(["/bin/bash", str(SCRIPTS / "python"), str(EXAMPLE), "--seconds", "60"], env=env, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True, start_new_session=True)
    try:
        line = process.stdout.readline()
        assert f"TRAIN_READY pid={process.pid}" in line
        process.terminate()
        stdout, stderr = process.communicate(timeout=5)
        assert process.returncode == 75, (stdout, stderr)
        checkpoint = json.loads((output / "checkpoint.json").read_text())
        assert checkpoint["exit_code"] == 75
        resumed = tmp_path / "resumed"
        result = subprocess.run([sys.executable, str(EXAMPLE), "--seconds", ".15"], env=dict(env, AURA_OUTPUT_DIR=str(resumed), AURA_RESUME_FROM=str(output)), capture_output=True, text=True, timeout=5)
        assert result.returncode == 0, result.stderr
        assert json.loads((resumed / "checkpoint.json").read_text())["step"] > checkpoint["step"]
    finally:
        clean_process(process)
