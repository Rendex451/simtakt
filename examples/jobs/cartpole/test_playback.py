import copy
import json
import math
from pathlib import Path
import runpy
import subprocess
import sys
import tempfile
import unittest

from play_in_sim import action, create_ground, validate_policy

try:
    from pxr import Usd, UsdGeom, UsdPhysics
except ImportError:
    Usd = None


def policy():
    return {
        "task": "Isaac-Cartpole-Direct-v0", "activation": "elu",
        "observation_order": ["pole_angle", "pole_velocity", "cart_position", "cart_velocity"],
        "dt": 1 / 120, "decimation": 2, "action_scale": 100,
        "layers": [
            {"weight": [[1, 0, 0, 0], [0, 1, 0, 0]], "bias": [0, 0]},
            {"weight": [[1, 0], [0, 1]], "bias": [0, 0]},
            {"weight": [[1, 0]], "bias": [0]},
        ],
    }


class PlaybackTests(unittest.TestCase):
    @unittest.skipIf(Usd is None, "usd-core is required for the procedural floor check")
    def test_procedural_floor_has_collision_and_no_asset_dependencies(self):
        stage = Usd.Stage.CreateInMemory()
        ground = create_ground(stage)
        self.assertTrue(ground.GetPrim().HasAPI(UsdPhysics.CollisionAPI))
        self.assertFalse(ground.GetPrim().HasAPI(UsdPhysics.RigidBodyAPI))
        self.assertEqual(list(ground.GetFaceVertexCountsAttr().Get()), [4])
        self.assertEqual(list(ground.GetFaceVertexIndicesAttr().Get()), [0, 1, 2, 3])
        self.assertTrue(all(point[2] == 0 for point in ground.GetPointsAttr().Get()))
        self.assertFalse(stage.GetRootLayer().GetExternalReferences())
        self.assertTrue(UsdGeom.Mesh.Get(stage, "/World/Ground"))

    def test_inference_uses_exported_weights_elu_and_effort_limit(self):
        p = policy()
        validate_policy(p)
        self.assertAlmostEqual(action(p, [-1, 0, 0, 0]), 100 * math.expm1(math.expm1(-1)))
        self.assertEqual(action(p, [1000, 0, 0, 0]), 400)
        p["layers"][-1]["weight"] = [[-1, 0]]
        self.assertEqual(action(p, [1000, 0, 0, 0]), -400)

    def test_rejects_incompatible_or_corrupted_policy(self):
        for field, value in (("task", "other"), ("activation", "tanh"), ("decimation", 1),
                             ("dt", 0.1), ("observation_order", []), ("action_scale", 1)):
            with self.subTest(field=field):
                p = policy()
                p[field] = value
                with self.assertRaises(ValueError):
                    validate_policy(p)
        p = policy()
        p["layers"][0]["weight"][0] = [0]
        with self.assertRaises(ValueError):
            validate_policy(p)
        p = policy()
        p["layers"][0]["weight"][0][0] = math.inf
        with self.assertRaises(ValueError):
            validate_policy(p)

    def test_generator_produces_self_contained_script_without_sim_imports_on_load(self):
        with tempfile.TemporaryDirectory() as directory:
            source, output = Path(directory) / "policy.json", Path(directory) / "play.py"
            expected = copy.deepcopy(policy())
            source.write_text(json.dumps(expected))
            result = subprocess.run([
                sys.executable, str(Path(__file__).with_name("prepare_playback.py")),
                str(source), "--output", str(output),
            ], capture_output=True, text=True)
            self.assertEqual(result.returncode, 0, result.stderr)
            namespace = runpy.run_path(str(output), run_name="validate_generated")
            self.assertEqual(namespace["POLICY"], expected)
            self.assertEqual(namespace["action"](expected, [1, 0, 0, 0]), 100)


if __name__ == "__main__":
    unittest.main()
