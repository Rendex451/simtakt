"""Train the Isaac Lab 2.3.2 G1 flat-ground policy or record it in SimTakt."""

import argparse
import os
from pathlib import Path
import signal

ASSET_ROOT = Path("/data/assets/nvidia/isaac/5.1")
TASK = "Isaac-Velocity-Flat-G1-v0"
PLAY_TASK = "Isaac-Velocity-Flat-G1-Play-v0"
CHECKPOINT = "model_final.pt"
ASSET_FILES = (
    "Isaac/IsaacLab/Robots/Unitree/G1/g1_minimal.usd",
    "Isaac/Environments/Grid/default_environment.usd",
)


class StopTraining(Exception):
    """Stop at the next rollout step and save the current policy."""


def main():
    from isaaclab.app import AppLauncher

    parser = argparse.ArgumentParser()
    parser.add_argument("--num_envs", type=int, default=128)
    parser.add_argument("--iterations", type=int, default=1500)
    parser.add_argument("--video_steps", type=int, default=0)
    AppLauncher.add_app_launcher_args(parser)
    args = parser.parse_args()
    if min(args.num_envs, args.iterations) < 1 or args.video_steps < 0:
        parser.error("num_envs and iterations must be positive; video_steps must be nonnegative")

    resume = os.environ.get("AURA_RESUME_FROM")
    checkpoint = Path(resume) / CHECKPOINT if resume else None
    if args.video_steps and checkpoint is None:
        parser.error("select a training run to resume from when recording a video")
    if checkpoint is not None and not checkpoint.is_file():
        raise FileNotFoundError(checkpoint)

    for path in ASSET_FILES:
        if not (ASSET_ROOT / path).is_file():
            raise FileNotFoundError(ASSET_ROOT / path)

    args.enable_cameras = args.enable_cameras or bool(args.video_steps)
    asset_settings = " ".join(
        f"--/persistent/isaac/asset_root/{name}={ASSET_ROOT}" for name in ("default", "cloud")
    )
    args.kit_args = f"{args.kit_args or ''} {asset_settings}".strip()

    app = AppLauncher(args).app
    stopping = False

    def stop(_signal, _frame):
        nonlocal stopping
        stopping = True

    signal.signal(signal.SIGTERM, stop)
    try:
        return run(args, checkpoint, lambda: stopping)
    finally:
        app.close()


def run(args, checkpoint, should_stop):
    import gymnasium as gym
    import torch
    from isaaclab.sim import PreviewSurfaceCfg
    from isaaclab_rl.rsl_rl import RslRlVecEnvWrapper
    import isaaclab_tasks  # noqa: F401
    from isaaclab_tasks.utils import load_cfg_from_registry, parse_env_cfg
    from rsl_rl.runners import OnPolicyRunner

    output = Path(os.environ["AURA_OUTPUT_DIR"])
    output.mkdir(parents=True, exist_ok=True)
    seed = int(os.environ.get("SEED", "42"))
    recording = bool(args.video_steps)
    task = PLAY_TASK if recording else TASK
    num_envs = 1 if recording else args.num_envs
    cfg = parse_env_cfg(task, device=args.device, num_envs=num_envs)
    cfg.seed = seed
    # The plane and lighting use local settings so the job requires only the robot and Grid assets.
    cfg.scene.terrain.visual_material = PreviewSurfaceCfg(diffuse_color=(0.39, 0.44, 0.47))
    cfg.scene.sky_light.spawn.texture_file = None
    if recording:
        cfg.viewer.origin_type = "asset_root"
        cfg.viewer.asset_name = "robot"
        cfg.viewer.eye = (2.4, -2.8, 1.3)
        cfg.viewer.lookat = (0.0, 0.0, -0.15)
        cfg.viewer.resolution = (800, 450)
        cfg.events.reset_base.params["pose_range"]["yaw"] = (0.0, 0.0)
        commands = cfg.commands.base_velocity
        commands.heading_command = False
        commands.rel_heading_envs = 0.0
        commands.rel_standing_envs = 0.0
        commands.ranges.lin_vel_x = (0.6, 0.6)
        commands.ranges.lin_vel_y = (0.0, 0.0)
        commands.ranges.ang_vel_z = (0.0, 0.0)

    agent = load_cfg_from_registry(task, "rsl_rl_cfg_entry_point")
    agent.device = args.device
    agent.seed = seed
    agent.logger = "tensorboard"
    raw_env = gym.make(task, cfg=cfg, render_mode="rgb_array" if recording else None)
    try:
        if recording:
            raw_env = gym.wrappers.RecordVideo(
                raw_env, video_folder=str(output / "videos"), name_prefix="g1-walk",
                step_trigger=lambda step: step == 0, video_length=args.video_steps, disable_logger=True,
            )
        env = RslRlVecEnvWrapper(raw_env, clip_actions=agent.clip_actions)
        runner = OnPolicyRunner(env, agent.to_dict(), log_dir=None if recording else str(output), device=args.device)
        if checkpoint is not None:
            runner.load(str(checkpoint), load_optimizer=not recording, map_location=args.device)
        if recording:
            policy = runner.get_inference_policy(device=args.device)
            obs = env.get_observations()
            print(f"PLAY_READY task={task} steps={args.video_steps}", flush=True)
            with torch.inference_mode():
                for _ in range(args.video_steps + 1):
                    if should_stop():
                        return 143
                    obs, _, _, _ = env.step(policy(obs))
        else:
            print(f"TRAIN_READY task={task} envs={num_envs} seed={seed}", flush=True)
            return train(runner, env, output, args.iterations, should_stop)
    finally:
        raw_env.close()

    videos = sorted((output / "videos").glob("*.mp4"))
    if not any(video.stat().st_size for video in videos):
        raise RuntimeError("No MP4 was recorded")
    print("VIDEO_READY videos/" + videos[0].name, flush=True)
    return 0


def train(runner, env, output, iterations, should_stop):
    step_environment = env.step

    def step(actions):
        if should_stop():
            raise StopTraining()
        return step_environment(actions)

    env.step = step
    stopped = False
    try:
        runner.learn(num_learning_iterations=iterations, init_at_random_ep_len=True)
    except StopTraining:
        stopped = True

    pending_checkpoint = output / "model_final.tmp.pt"
    runner.save(str(pending_checkpoint))
    pending_checkpoint.replace(output / CHECKPOINT)
    print(f"CHECKPOINT_READY {CHECKPOINT}", flush=True)
    return 75 if stopped or should_stop() else 0


if __name__ == "__main__":
    raise SystemExit(main())
