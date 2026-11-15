"""Cartpole PPO для Isaac Lab 2.3.2 / RSL-RL 3.1.2, запускается через AURA Jobs."""
import argparse
import hashlib
import json
import os
from pathlib import Path
import signal


TASK = "Isaac-Cartpole-Direct-v0"
ASSET_ROOT = "/data/assets/nvidia/isaac/5.1"


def main():
    from isaaclab.app import AppLauncher

    parser = argparse.ArgumentParser()
    parser.add_argument("--num_envs", type=int, default=512)
    parser.add_argument("--iterations", type=int, default=300)
    AppLauncher.add_app_launcher_args(parser)
    args = parser.parse_args()
    args.device = args.device or "cuda:0"
    if args.num_envs < 4 or args.iterations < 1:
        parser.error("num_envs >= 4 and iterations >= 1 are required")
    usd = Path(ASSET_ROOT) / "Isaac/IsaacLab/Robots/Classic/Cartpole/cartpole.usd"
    if not usd.is_file():
        raise FileNotFoundError(f"Cartpole asset is missing: {usd}")
    root_args = " ".join(
        f"--/persistent/isaac/asset_root/{key}={ASSET_ROOT}"
        for key in ("default", "cloud")
    )
    args.kit_args = root_args + " " + (args.kit_args or "")
    app = AppLauncher(args).app
    stopping = False

    def on_term(signum, frame):
        nonlocal stopping
        stopping = True

    signal.signal(signal.SIGTERM, on_term)
    try:
        return train(args, lambda: stopping)
    finally:
        app.close()


def train(args, should_stop):
    import gymnasium as gym
    import torch
    from rsl_rl.runners import OnPolicyRunner
    from isaaclab_rl.rsl_rl import RslRlVecEnvWrapper
    import isaaclab_tasks  # noqa: F401: register tasks after SimulationApp starts
    from isaaclab_tasks.utils import load_cfg_from_registry, parse_env_cfg

    output = Path(os.environ["AURA_OUTPUT_DIR"])
    output.mkdir(parents=True, exist_ok=True)
    cfg = parse_env_cfg(TASK, device=args.device, num_envs=args.num_envs)
    agent = load_cfg_from_registry(TASK, "rsl_rl_cfg_entry_point")
    agent.device = args.device
    agent.seed = cfg.seed = int(os.environ.get("SEED", "42"))
    agent.logger = "tensorboard"
    cfg.robot_cfg.spawn.usd_path = str(Path(ASSET_ROOT) / "Isaac/IsaacLab/Robots/Classic/Cartpole/cartpole.usd")
    env = RslRlVecEnvWrapper(gym.make(TASK, cfg=cfg), clip_actions=agent.clip_actions)
    runner = OnPolicyRunner(env, agent.to_dict(), log_dir=str(output), device=args.device)
    resume = os.environ.get("AURA_RESUME_FROM")
    if resume:
        runner.load(str(Path(resume) / "model_final.pt"))
    original_step = env.step

    class CheckpointRequested(Exception):
        pass

    def step(actions):
        if should_stop():
            raise CheckpointRequested()
        return original_step(actions)

    env.step = step
    print(f"TRAIN_READY task={TASK} pid={os.getpid()} envs={args.num_envs}", flush=True)
    interrupted = False
    try:
        try:
            runner.learn(num_learning_iterations=args.iterations, init_at_random_ep_len=True)
        except CheckpointRequested:
            interrupted = True
        temporary = output / "model_final.tmp.pt"
        runner.save(str(temporary))
        temporary.replace(output / "model_final.pt")
        # Нормализация выключена в конфигурации этой задачи; переносим только actor.
        actor = runner.alg.policy.actor
        layers = [
            {"weight": module.weight.detach().cpu().tolist(), "bias": module.bias.detach().cpu().tolist()}
            for module in actor if isinstance(module, torch.nn.Linear)
        ]
        exported = {
            "task": TASK, "activation": "elu", "layers": layers, "seed": cfg.seed,
            "observation_normalization": "none",
            "observation_order": ["pole_angle", "pole_velocity", "cart_position", "cart_velocity"],
            "action_scale": cfg.action_scale, "dt": cfg.sim.dt, "decimation": cfg.decimation,
            "asset_path": cfg.robot_cfg.spawn.usd_path,
        }
        policy_bytes = json.dumps(exported).encode("utf-8")
        (output / "policy.json").write_bytes(policy_bytes)
        manifest = {
            "schema_version": 1, "adapter": "cartpole-rsl-rl-v1",
            "observation_normalization": "none",
            "task": TASK, "sim_version": "5.1.0",
            "checkpoint": "model_final.pt", "policy": "policy.json",
            "policy_sha256": hashlib.sha256(policy_bytes).hexdigest(),
        }
        (output / "policy-manifest.json").write_text(json.dumps(manifest, indent=2))
        if not interrupted:
            policy = runner.get_inference_policy(device=args.device)
            env.unwrapped.reset()
            obs = env.get_observations()
            lengths = torch.zeros(args.num_envs, device=args.device)
            completed = []
            try:
                with torch.inference_mode():
                    for _ in range(600):
                        obs, _, dones, _ = env.step(policy(obs))
                        lengths += 1
                        ended = dones.bool().flatten()
                        completed.extend(lengths[ended].cpu().tolist())
                        lengths[ended] = 0
            except CheckpointRequested:
                interrupted = True
            if completed:
                result = {"episodes": len(completed), "mean_episode_steps": sum(completed) / len(completed),
                          "max_episode_steps": max(completed), "episode_limit_steps": int(env.max_episode_length)}
                (output / "evaluation.json").write_text(json.dumps(result, indent=2))
                print("EVALUATION " + json.dumps(result), flush=True)
        return 75 if interrupted else 0
    finally:
        env.close()


if __name__ == "__main__":
    raise SystemExit(main())
