"""Проверка AURA: exec/PID 1, checkpoint 75 и resume без зависимости от RL-фреймворка.

--simulation-app включает настоящий Isaac Sim. SIGTERM обрабатывается после
SimulationApp: Kit при старте устанавливает собственные обработчики сигналов.
"""
import argparse
import json
import os
from pathlib import Path
import signal
import sys
import time


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--seconds", type=float, default=600)
    parser.add_argument("--simulation-app", action="store_true")
    args = parser.parse_args()
    if args.seconds <= 0:
        parser.error("--seconds must be positive")

    output = Path(os.environ["AURA_OUTPUT_DIR"])
    output.mkdir(parents=True, exist_ok=True)
    step = 0
    if os.environ.get("AURA_RESUME_FROM"):
        checkpoint = Path(os.environ["AURA_RESUME_FROM"]) / "checkpoint.json"
        step = int(json.loads(checkpoint.read_text())["step"])
        print(f"RESUMED step={step}", flush=True)

    app = None
    if args.simulation_app:
        from isaacsim import SimulationApp

        app = SimulationApp({"headless": True})

    stopping = False

    def on_term(signum, frame):
        nonlocal stopping
        stopping = True

    signal.signal(signal.SIGTERM, on_term)
    print(f"TRAIN_READY pid={os.getpid()} python={sys.executable} step={step}", flush=True)
    deadline = time.monotonic() + args.seconds
    while not stopping and time.monotonic() < deadline:
        if app is not None:
            app.update()
        step += 1
        time.sleep(0.05)

    exit_code = 75 if stopping else 0
    checkpoint = {"job_id": os.environ["AURA_JOB_ID"], "step": step, "exit_code": exit_code}
    tmp = output / "checkpoint.json.tmp"
    with tmp.open("w") as stream:
        json.dump(checkpoint, stream)
        stream.flush()
        os.fsync(stream.fileno())
    tmp.replace(output / "checkpoint.json")
    print(f"CHECKPOINT step={step} exit_code={exit_code}", flush=True)
    if app is not None:
        app.close()
    return exit_code


if __name__ == "__main__":
    sys.exit(main())
