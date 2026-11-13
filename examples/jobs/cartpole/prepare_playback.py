"""Встраивает скачанную policy.json в скрипт для Script Editor Isaac Sim."""
import argparse
import ast
import json
from pathlib import Path

from play_in_sim import validate_policy


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("policy", type=Path)
    parser.add_argument("--output", type=Path, default=Path("cartpole_playback.py"))
    args = parser.parse_args()
    if args.policy.resolve() == args.output.resolve():
        parser.error("output must differ from policy.json")
    if args.policy.stat().st_size > 2 << 20:
        parser.error("policy.json exceeds 2 MiB")
    policy = json.loads(args.policy.read_text())
    validate_policy(policy)
    template = Path(__file__).with_name("play_in_sim.py").read_text()
    script = template.replace("POLICY = None", "POLICY = json.loads(" + repr(json.dumps(policy)) + ")", 1)
    ast.parse(script)
    args.output.write_text(script)
    print(f"Script Editor file: {args.output.resolve()}")


if __name__ == "__main__":
    main()
