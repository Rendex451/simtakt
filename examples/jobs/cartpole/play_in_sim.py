"""Выполняется внутри новой сессии Isaac Sim 5.1.

prepare_playback.py встраивает policy.json в POLICY. Сцена заменяется тестовым Cartpole.
"""
import asyncio
import json
import math
from pathlib import Path


POLICY = None
ASSET = "/data/assets/nvidia/isaac/5.1/Isaac/IsaacLab/Robots/Classic/Cartpole/cartpole.usd"
OBSERVATIONS = ["pole_angle", "pole_velocity", "cart_position", "cart_velocity"]


def validate_policy(policy):
    if policy.get("observation_normalization", "none") != "none":
        raise ValueError("Expected actor without observation normalization")
    if policy.get("task") != "Isaac-Cartpole-Direct-v0" or policy.get("activation") != "elu":
        raise ValueError("Expected Cartpole Direct policy with ELU activation")
    if policy.get("observation_order") != OBSERVATIONS:
        raise ValueError("Unexpected observation order")
    if not math.isclose(policy.get("dt", 0), 1 / 120) or policy.get("decimation") != 2:
        raise ValueError("Expected physics at 120 Hz and policy at 60 Hz")
    if policy.get("action_scale") != 100:
        raise ValueError("Expected action_scale=100")
    layers = policy.get("layers", [])
    if len(layers) != 3:
        raise ValueError("Expected three linear actor layers")
    width = 4
    for layer in layers:
        weights, bias = layer["weight"], layer["bias"]
        if not weights or len(weights) > 512 or len(weights) != len(bias):
            raise ValueError("Invalid actor layer dimensions")
        if any(len(row) != width for row in weights):
            raise ValueError("Invalid actor input dimensions")
        if not all(math.isfinite(v) for row in weights for v in row) or not all(math.isfinite(v) for v in bias):
            raise ValueError("Non-finite actor parameters")
        width = len(weights)
    if width != 1:
        raise ValueError("Expected one output action")


def action(policy, observation):
    values = list(observation)
    for index, layer in enumerate(policy["layers"]):
        values = [sum(w * v for w, v in zip(row, values)) + bias
                  for row, bias in zip(layer["weight"], layer["bias"])]
        if index < len(policy["layers"]) - 1:
            values = [value if value >= 0 else math.expm1(value) for value in values]
    force = values[0] * policy["action_scale"]
    if not math.isfinite(force):
        raise ValueError("Non-finite policy action")
    return max(-400.0, min(400.0, force))


async def play(policy):
    validate_policy(policy)
    if not Path(ASSET).is_file():
        raise FileNotFoundError(f"Create the instance with the Cartpole asset prefix: {ASSET}")
    import builtins
    import numpy as np
    import omni.usd
    from pxr import PhysxSchema, Sdf, UsdLux, UsdPhysics, UsdUtils
    from isaacsim.core.api import World
    from isaacsim.core.prims import SingleArticulation
    from isaacsim.core.utils.stage import add_reference_to_stage
    from isaacsim.core.utils.viewports import set_camera_view

    _, _, unresolved = UsdUtils.ComputeAllDependencies(ASSET)
    if unresolved:
        raise FileNotFoundError("Unresolved Cartpole USD dependencies: " + ", ".join(map(str, unresolved)))
    old = World.instance()
    if old is not None:
        await old.stop_async()
        World.clear_instance()
    await omni.usd.get_context().new_stage_async()
    world = World(stage_units_in_meters=1.0, physics_dt=1 / 120, rendering_dt=1 / 60)
    await world.initialize_simulation_context_async()
    stage = omni.usd.get_context().get_stage()
    create_ground(stage)
    light = UsdLux.DomeLight.Define(stage, "/World/Light")
    light.CreateIntensityAttr(2000.0)
    add_reference_to_stage(ASSET, "/World/Cartpole")
    # Совпадает с implicit-actuator конфигурацией Cartpole в Isaac Lab 2.3.2.
    for prim in stage.Traverse():
        if not prim.GetPath().HasPrefix(Sdf.Path("/World/Cartpole")):
            continue
        if prim.IsA(UsdPhysics.PrismaticJoint) or prim.IsA(UsdPhysics.RevoluteJoint):
            linear = prim.IsA(UsdPhysics.PrismaticJoint)
            drive = UsdPhysics.DriveAPI.Apply(prim, "linear" if linear else "angular")
            drive.CreateStiffnessAttr(0.0)
            drive.CreateDampingAttr(10.0 if linear else 0.0)
            drive.CreateMaxForceAttr(400.0)
            drive.CreateTargetPositionAttr(0.0)
            drive.CreateTargetVelocityAttr(0.0)
        if prim.HasAPI(UsdPhysics.ArticulationRootAPI):
            root = PhysxSchema.PhysxArticulationAPI.Apply(prim)
            root.CreateEnabledSelfCollisionsAttr(False)
            root.CreateSolverPositionIterationCountAttr(4)
            root.CreateSolverVelocityIterationCountAttr(0)
    robot = world.scene.add(SingleArticulation(
        prim_path="/World/Cartpole", name="cartpole", position=np.array([0.0, 0.0, 2.0])))
    await world.reset_async()
    cart = robot.get_dof_index("slider_to_cart")
    pole = robot.get_dof_index("cart_to_pole")
    state = {"step": 0, "force": 0.0, "seconds": 0.0, "episodes": 0}
    rng = np.random.default_rng(policy.get("seed", 42))

    def reset_episode():
        positions = np.zeros(robot.num_dof)
        positions[pole] = rng.uniform(-math.pi / 4, math.pi / 4)
        robot.set_joint_positions(positions)
        robot.set_joint_velocities(np.zeros(robot.num_dof))
        state.update(step=0, force=0.0, seconds=0.0)

    def control(dt):
        positions, velocities = robot.get_joint_positions(), robot.get_joint_velocities()
        if positions is None or velocities is None:
            return
        failed = abs(positions[cart]) > 3.0 or abs(positions[pole]) > math.pi / 2
        if failed or state["seconds"] >= 5.0:
            state["episodes"] += 1
            print(f"[cartpole] episode={state['episodes']} seconds={state['seconds']:.2f} failed={failed}")
            reset_episode()
            positions, velocities = robot.get_joint_positions(), robot.get_joint_velocities()
        if state["step"] % 2 == 0:
            observation = [positions[pole], velocities[pole], positions[cart], velocities[cart]]
            state["force"] = action(policy, observation)
        efforts = np.zeros(robot.num_dof)
        efforts[cart] = state["force"]
        robot.set_joint_efforts(efforts)
        state["step"] += 1
        state["seconds"] += dt

    reset_episode()
    world.add_physics_callback("aura_cartpole_policy", control)
    set_camera_view(eye=np.array([6.0, -8.0, 4.5]), target=np.array([0.0, 0.0, 2.3]))
    builtins.AURA_CARTPOLE = {"world": world, "robot": robot, "state": state}
    await world.play_async()
    print("[cartpole] trained policy is running; press Pause to pause playback")


def create_ground(stage):
    """Статический пол строится без поиска каталога или загрузки USD-ассетов."""
    from pxr import UsdGeom, UsdPhysics

    ground = UsdGeom.Mesh.Define(stage, "/World/Ground")
    ground.CreatePointsAttr([(-100.0, -100.0, 0.0), (100.0, -100.0, 0.0),
                             (100.0, 100.0, 0.0), (-100.0, 100.0, 0.0)])
    ground.CreateFaceVertexCountsAttr([4])
    ground.CreateFaceVertexIndicesAttr([0, 1, 2, 3])
    ground.CreateSubdivisionSchemeAttr("none")
    ground.CreateDisplayColorAttr([(0.3, 0.3, 0.3)])
    ground.CreateExtentAttr([(-100.0, -100.0, 0.0), (100.0, 100.0, 0.0)])
    UsdPhysics.CollisionAPI.Apply(ground.GetPrim())
    return ground


if __name__ == "__main__":
    if POLICY is None:
        raise RuntimeError("Run prepare_playback.py with the downloaded policy.json first")
    import builtins
    task = asyncio.ensure_future(play(POLICY))
    builtins.AURA_CARTPOLE_TASK = task

    def report_result(future):
        if not future.cancelled() and future.exception() is not None:
            import traceback
            traceback.print_exception(future.exception())

    task.add_done_callback(report_result)
