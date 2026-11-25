"""Walk to a table, grasp a cube with the right hand, and move it in Isaac Lab 2.3.2."""

import argparse
from dataclasses import asdict, dataclass
import json
import math
import os
from pathlib import Path
import random
import signal

ASSET_ROOT = Path("/data/assets/nvidia/isaac/5.1")
ROBOT_ASSET = "Isaac/Robots/Unitree/G1/g1.usd"
WALK_POLICY = "Isaac/IsaacLab/Policies/Agile/agile_locomotion.pt"
GRID_ASSET = "Isaac/Environments/Grid/default_environment.usd"
TABLE_HEIGHT = 0.80
CUBE_EDGE = 0.065
CUBE_XY = (0.18, 1.49)
GOAL_XY = (0.00, 1.49)
GOAL_RADIUS = 0.05
MIN_LIFT = 0.08
BASE_GOAL_Y = 1.15
HAND_JOINTS = (
    "right_hand_index_0_joint", "right_hand_index_1_joint",
    "right_hand_middle_0_joint", "right_hand_middle_1_joint",
    "right_hand_thumb_0_joint", "right_hand_thumb_1_joint", "right_hand_thumb_2_joint",
)
CLOSED = (0.85, 0.65, 0.85, 0.65, 0.0, -0.55, -0.8)


@dataclass(frozen=True)
class Grasp:
    lateral: float = 0.0
    setback: float = 0.125
    height: float = 0.070
    curl: float = 1.0


class StopRun(Exception):
    """The manager requested termination."""


class EarlyEnd(Exception):
    """The robot did not reach a valid state for the next phase."""


def build_environment(seed, device, render):
    import isaaclab.sim as sim
    from isaaclab.assets import AssetBaseCfg, RigidObjectCfg
    from isaaclab.controllers import DifferentialIKControllerCfg
    from isaaclab.envs import ManagerBasedRLEnv, ManagerBasedRLEnvCfg, mdp
    from isaaclab.managers import EventTermCfg
    from isaaclab.scene import InteractiveSceneCfg
    from isaaclab.utils import configclass
    from isaaclab_assets.robots.unitree import G1_29DOF_CFG
    from isaaclab_tasks.manager_based.locomanipulation.pick_place.configs.action_cfg import AgileBasedLowerBodyActionCfg
    from isaaclab_tasks.manager_based.locomanipulation.pick_place.configs.agile_locomotion_observation_cfg import (
        AgileTeacherPolicyObservationsCfg,
    )

    def box(name, position, size, color, *, solid=True):
        return AssetBaseCfg(
            prim_path="{ENV_REGEX_NS}/" + name,
            init_state=AssetBaseCfg.InitialStateCfg(pos=position),
            spawn=sim.CuboidCfg(
                size=size,
                collision_props=sim.CollisionPropertiesCfg() if solid else None,
                visual_material=sim.PreviewSurfaceCfg(diffuse_color=color),
            ),
        )

    @configclass
    class Scene(InteractiveSceneCfg):
        robot = G1_29DOF_CFG.replace(prim_path="{ENV_REGEX_NS}/Robot")
        floor = AssetBaseCfg(
            prim_path="/World/Ground",
            spawn=sim.GroundPlaneCfg(usd_path=str(ASSET_ROOT / GRID_ASSET)),
        )
        top = box("Table", (0.0, 1.65, TABLE_HEIGHT - 0.04), (1.0, 0.55, 0.08), (0.30, 0.21, 0.14))
        left_leg = box("LeftLeg", (-0.37, 1.65, 0.36), (0.07, 0.48, 0.72), (0.18, 0.17, 0.16))
        right_leg = box("RightLeg", (0.37, 1.65, 0.36), (0.07, 0.48, 0.72), (0.18, 0.17, 0.16))
        marker = box("Goal", (*GOAL_XY, TABLE_HEIGHT + 0.001), (0.12, 0.12, 0.002), (0.07, 0.76, 0.34), solid=False)
        cube = RigidObjectCfg(
            prim_path="{ENV_REGEX_NS}/Cube",
            init_state=RigidObjectCfg.InitialStateCfg(pos=(*CUBE_XY, TABLE_HEIGHT + CUBE_EDGE / 2 + 0.003)),
            spawn=sim.CuboidCfg(
                size=(CUBE_EDGE,) * 3,
                rigid_props=sim.RigidBodyPropertiesCfg(),
                mass_props=sim.MassPropertiesCfg(mass=0.045),
                collision_props=sim.CollisionPropertiesCfg(contact_offset=0.003, rest_offset=0.0),
                physics_material=sim.RigidBodyMaterialCfg(
                    static_friction=1.4, dynamic_friction=1.1, friction_combine_mode="max",
                ),
                visual_material=sim.PreviewSurfaceCfg(diffuse_color=(0.98, 0.28, 0.04)),
            ),
        )
        light = AssetBaseCfg(prim_path="/World/Light", spawn=sim.DomeLightCfg(intensity=1800.0))

    @configclass
    class Actions:
        lower_body_joint_pos = AgileBasedLowerBodyActionCfg(
            asset_name="robot",
            joint_names=[".*_hip_.*_joint", ".*_knee_joint", ".*_ankle_.*_joint"],
            policy_output_scale=0.25,
            obs_group_name="lower_body_policy",
            policy_path=str(ASSET_ROOT / WALK_POLICY),
        )
        right_wrist = mdp.DifferentialInverseKinematicsActionCfg(
            asset_name="robot",
            joint_names=["right_shoulder_.*_joint", "right_elbow_joint", "right_wrist_.*_joint"],
            body_name="right_wrist_yaw_link",
            controller=DifferentialIKControllerCfg(
                command_type="pose", use_relative_mode=False, ik_method="dls", ik_params={"lambda_val": 0.08},
            ),
        )
        right_fingers = mdp.JointPositionActionCfg(
            asset_name="robot", joint_names=list(HAND_JOINTS), preserve_order=True, use_default_offset=False,
        )

    @configclass
    class Observations:
        lower_body_policy = AgileTeacherPolicyObservationsCfg()

    @configclass
    class Events:
        reset = EventTermCfg(func=mdp.reset_scene_to_default, mode="reset")

    @configclass
    class EmptyTerms:
        pass

    cfg = ManagerBasedRLEnvCfg(
        scene=Scene(num_envs=1, env_spacing=3.0),
        actions=Actions(),
        observations=Observations(),
        events=Events(),
        rewards=EmptyTerms(),
        terminations=EmptyTerms(),
        seed=seed,
        decimation=4,
        episode_length_s=30.0,
    )
    cfg.scene.robot.spawn.usd_path = str(ASSET_ROOT / ROBOT_ASSET)
    cfg.sim.device = device
    cfg.sim.dt = 1 / 200
    cfg.sim.render_interval = cfg.decimation
    cfg.viewer.eye = (2.35, -0.45, 1.62)
    cfg.viewer.lookat = (0.0, 1.0, 0.64)
    cfg.viewer.resolution = (640, 360)
    return ManagerBasedRLEnv(cfg, render_mode="rgb_array" if render else None)


def run_episode(env, grasp, stopped):
    import torch
    from isaaclab.utils.math import quat_apply_inverse, quat_from_euler_xyz, subtract_frame_transforms, yaw_quat

    env.reset()
    scene = env.unwrapped.scene
    robot = scene["robot"]
    cube = scene["cube"]
    wrist_index = robot.find_bodies("right_wrist_yaw_link")[0][0]
    terms = env.unwrapped.action_manager
    if terms.active_terms != ["lower_body_joint_pos", "right_wrist", "right_fingers"] or terms.total_action_dim != 18:
        raise RuntimeError(f"Unexpected G1 action layout: {terms.active_terms} ({terms.total_action_dim})")

    def tensor(values):
        return torch.as_tensor(values, dtype=torch.float32, device=env.unwrapped.device).view(1, -1)

    def wrist_pose():
        position = robot.data.body_link_pos_w[:, wrist_index]
        orientation = robot.data.body_link_quat_w[:, wrist_index]
        return position.clone(), orientation.clone()

    def pelvis_pose():
        return robot.data.root_link_pos_w, robot.data.root_link_quat_w

    standing_height = pelvis_pose()[0][0, 2].item()
    open_hand = tensor((0.0,) * len(HAND_JOINTS))
    closed_hand = tensor(tuple(angle * grasp.curl for angle in CLOSED))
    park = subtract_frame_transforms(*pelvis_pose(), *wrist_pose())
    roll, pitch, yaw = tensor((-math.pi / 2, 0.0, math.pi / 2)).unbind(dim=1)
    grasp_orientation = quat_from_euler_xyz(roll, pitch, yaw)
    nominal_cube_height = TABLE_HEIGHT + CUBE_EDGE / 2
    max_height = nominal_cube_height
    phase = "settle"
    phases = []
    flags = {"approached": False, "lifted": False}
    dt = env.unwrapped.step_dt

    def step(position, orientation, fingers, vx=0.0, vy=0.0, yaw_rate=0.0, local=False, height=0.75):
        nonlocal max_height
        if stopped():
            raise StopRun
        if not local:
            position, orientation = subtract_frame_transforms(*pelvis_pose(), position, orientation)
        leg_command = tensor((vx, vy, yaw_rate, height))
        env.step(torch.cat((leg_command, position, orientation, fingers), dim=1))
        root, _ = pelvis_pose()
        cube_height = cube.data.root_pos_w[0, 2].item()
        max_height = max(max_height, cube_height)
        if root[0, 2].item() < standing_height - 0.28:
            raise EarlyEnd("robot_fell")
        if cube_height < TABLE_HEIGHT - 0.2:
            raise EarlyEnd("cube_fell")

    def start(name):
        nonlocal phase
        phase = name
        phases.append(name)
        print(f"G1_PHASE {name}", flush=True)

    def move(name, target, fingers, seconds, *, start_fingers=None, height=0.75):
        start(name)
        origin, orientation = wrist_pose()
        # Choose a common quaternion hemisphere before interpolating.
        goal = torch.where((orientation * grasp_orientation).sum(dim=-1, keepdim=True) < 0,
                           -grasp_orientation, grasp_orientation)
        steps = max(1, round(seconds / dt))
        for index in range(1, steps + 1):
            ratio = index / steps
            weight = ratio * ratio * (3.0 - 2.0 * ratio)
            pose = torch.lerp(origin, target, weight)
            quat = torch.nn.functional.normalize(torch.lerp(orientation, goal, weight), dim=-1)
            command = torch.lerp(start_fingers, fingers, weight) if start_fingers is not None else fingers
            step(pose, quat, command, height=height)

    failure = ""
    try:
        start("settle")
        for _ in range(round(0.65 / dt)):
            step(*park, open_hand, local=True, height=0.76)
        start("approach")
        for _ in range(round(6.0 / dt)):
            root, quat = pelvis_pose()
            y_error = BASE_GOAL_Y - root[0, 1].item()
            if abs(y_error) <= 0.06 and abs(root[0, 0].item()) <= 0.15:
                flags["approached"] = True
                break
            world_error = tensor((-root[0, 0].item(), y_error, 0.0))
            local_error = quat_apply_inverse(yaw_quat(quat), world_error)[0]
            forward = torch.clamp(local_error[0], -0.18, 0.36).item()
            sideways = torch.clamp(local_error[1], -0.12, 0.12).item()
            heading = math.atan2(
                2 * (quat[0, 0] * quat[0, 3] + quat[0, 1] * quat[0, 2]).item(),
                1 - 2 * (quat[0, 2] ** 2 + quat[0, 3] ** 2).item(),
            )
            yaw_rate = max(-0.45, min(0.45, math.remainder(math.pi / 2 - heading, 2 * math.pi)))
            step(*park, open_hand, vx=forward, vy=sideways, yaw_rate=yaw_rate, local=True, height=0.76)
        if not flags["approached"]:
            raise EarlyEnd("table_out_of_reach")
        for _ in range(round(0.65 / dt)):
            step(*park, open_hand, local=True, height=0.75)

        cube_start = cube.data.root_pos_w.clone()
        wrist_target = cube_start + tensor((grasp.lateral, -grasp.setback, grasp.height))
        lift_delta = tensor((0.0, 0.0, 0.13))
        transfer_delta = tensor((GOAL_XY[0] - CUBE_XY[0], 0.0, 0.0))
        move("pregrasp", wrist_target + lift_delta, open_hand, 1.0)
        move("reach", wrist_target, open_hand, 0.85)
        move("close", wrist_target, closed_hand, 0.70, start_fingers=open_hand)
        move("lift", wrist_target + lift_delta, closed_hand, 1.0)
        flags["lifted"] = cube.data.root_pos_w[0, 2].item() - nominal_cube_height >= MIN_LIFT
        if not flags["lifted"]:
            raise EarlyEnd("cube_did_not_lift")
        move("transfer", wrist_target + lift_delta + transfer_delta, closed_hand, 1.2)
        move("lower", wrist_target + transfer_delta + tensor((0.0, 0.0, 0.015)), closed_hand, 0.9)
        move("release", wrist_target + transfer_delta + tensor((0.0, 0.0, 0.015)), open_hand, 0.7, start_fingers=closed_hand)
        move("retreat", wrist_target + lift_delta + transfer_delta, open_hand, 1.0)
    except EarlyEnd as error:
        failure = str(error)

    final = tuple(float(value) for value in cube.data.root_pos_w[0].tolist())
    velocity = cube.data.root_lin_vel_w[0].norm().item()
    distance = math.dist(final[:2], GOAL_XY)
    settled = abs(final[2] - nominal_cube_height) <= 0.035 and velocity <= 0.10
    success = flags["lifted"] and settled and distance <= GOAL_RADIUS and not failure
    return {
        "success": success, "last_phase": phase, "phases": phases,
        "failure": failure or ("" if success else "cube_not_settled_in_goal"),
        **flags, "max_lift_m": round(max_height - nominal_cube_height, 4),
        "goal_distance_m": round(distance, 4), "cube_final_xyz_m": final,
        "cube_final_speed_m_s": round(velocity, 4), "settled": settled, "grasp": asdict(grasp),
    }


def candidates(trials, seed):
    yield Grasp()
    rng = random.Random(seed)
    for _ in range(trials - 1):
        yield Grasp(
            lateral=rng.uniform(-0.024, 0.024), setback=rng.uniform(0.105, 0.155),
            height=rng.uniform(0.055, 0.105), curl=rng.uniform(0.78, 1.12),
        )


def rank(result):
    return (result["success"], result["lifted"], result["approached"],
            -result["goal_distance_m"] if result["lifted"] else result["max_lift_m"])


def execute(args, output, seed, stopped):
    import gymnasium as gym
    import torch

    env = build_environment(seed, args.device, args.video)
    best = None
    results = []
    try:
        if args.video:
            env = gym.wrappers.RecordVideo(
                env, video_folder=str(output / "videos"), name_prefix="g1-cube",
                episode_trigger=lambda episode: episode == 0, disable_logger=True,
            )
        trials = candidates(args.trials, seed)
        if args.replay_best:
            source = Path(os.environ["AURA_RESUME_FROM"]) / "best-grasp.json"
            trials = (Grasp(**json.loads(source.read_text())),)
        with torch.inference_mode():
            for trial, grasp in enumerate(trials, start=1):
                report = run_episode(env, grasp, stopped)
                results.append({"trial": trial, **report})
                if best is None or rank(report) > rank(best):
                    best = report
                    (output / "best-grasp.json").write_text(json.dumps(asdict(grasp), indent=2) + "\n")
                (output / "rollouts.json").write_text(json.dumps(results, indent=2) + "\n")
                print("G1_RESULT " + json.dumps(results[-1]), flush=True)
    finally:
        env.close()
    if args.video and not any(file.stat().st_size for file in (output / "videos").glob("*.mp4")):
        raise RuntimeError("No video was recorded")


def main():
    from isaaclab.app import AppLauncher

    parser = argparse.ArgumentParser()
    parser.add_argument("--video", action="store_true")
    parser.add_argument("--trials", type=int, default=1)
    parser.add_argument("--replay-best", action="store_true")
    AppLauncher.add_app_launcher_args(parser)
    args = parser.parse_args()
    if args.trials < 1 or (args.trials != 1 and (args.video or args.replay_best)):
        parser.error("use one trial for recording/replay, and use --trials N without --video for tuning")
    if args.replay_best and not os.environ.get("AURA_RESUME_FROM"):
        parser.error("select the tuning run in Resume from")
    for relative in (ROBOT_ASSET, WALK_POLICY, GRID_ASSET):
        if not (ASSET_ROOT / relative).is_file():
            raise FileNotFoundError(ASSET_ROOT / relative)

    output = Path(os.environ["AURA_OUTPUT_DIR"])
    output.mkdir(parents=True, exist_ok=True)
    seed = int(os.environ.get("SEED", "42"))
    args.enable_cameras = args.enable_cameras or args.video
    roots = " ".join(f"--/persistent/isaac/asset_root/{key}={ASSET_ROOT}" for key in ("default", "cloud"))
    args.kit_args = f"{args.kit_args or ''} {roots}".strip()
    app = AppLauncher(args).app
    stopping = False

    def on_stop(_signal, _frame):
        nonlocal stopping
        stopping = True

    signal.signal(signal.SIGTERM, on_stop)
    try:
        execute(args, output, seed, lambda: stopping)
    except StopRun:
        return 143
    finally:
        app.close()
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
