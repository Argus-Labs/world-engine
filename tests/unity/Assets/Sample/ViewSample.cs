using System;
using System.Threading.Tasks;
using Shard.Combat;
using UnityEngine;
using WorldEngine.World.Unity;

namespace WorldEngine.World.UnitySample
{
    /// <summary>Draw each Health row as a column. Run with -worldHost ADDRESS -worldViews.</summary>
    internal sealed class ViewSample : MonoBehaviour
    {
        private static readonly Color[] Colors =
        {
            new Color(0.36f, 0.85f, 0.88f), new Color(1f, 0.58f, 0.34f), new Color(0.75f, 0.57f, 1f)
        };

        private Material? _material;

        public async void Begin(string address)
        {
            try
            {
                Application.targetFrameRate = 60;
                Application.runInBackground = true;
                var runner = gameObject.AddComponent<WorldRunner>();
                var client = runner.Create(CombatShard.Project, _ => address);
                await client.SignInAsync(destroyCancellationToken);
                var shard = await client.ConnectAsync<CombatShard>(destroyCancellationToken);

                if (!Application.isBatchMode) SetUpCamera();
                using var views = runner.Bind<Health>(shard, Column, SetHeight);
                Entity[] ids = shard.State.Table<Health>().Entities.ToArray();
                Array.Sort(ids);
                if (ids.Length < 2 || views.Count != ids.Length) throw new Exception("Missing initial views");
                GameObject first = views.Get(ids[0])!;
                GameObject second = views.Get(ids[1])!;
                bool blended = false;
                views.Interpolate = (view, previous, current, alpha) =>
                {
                    if (view == first && previous.Current == 100 && current.Current == 40 && alpha >= 0 && alpha <= 1)
                        blended = true;
                };
                // All rows are locally marked in this second binding. The first still interpolates.
                using var local = runner.Bind<Health>(shard, _ => new GameObject("Local"), (_, _) => { });
                local.TrackOwnership<Health>((_, _) => { });
                bool predicted = false;
                local.RenderOwner = (_, _) => predicted = true;
                local.Interpolate = (_, _, _, _) => throw new Exception("Interpolated a locally owned row");
                SampleMain.Say("SAMPLE views created " + views.Count);
                await Pause();

                if (!predicted || !local.IsOwner(ids[0])) throw new Exception("No local rendering");
                CheckMovement();
                var smoothing = new PositionCorrection();
                smoothing.Preserve(Vector3.right * 4, Vector3.zero, 2);
                if (smoothing.Apply(Vector3.zero, .05f, .05f) != Vector3.right)
                    throw new Exception("Invalid presentation correction");

                if (!(await shard.Combat.Attack(ids[0], 60)).Ok) throw new Exception("Update rejected");
                await Pause();
                if (!blended || views.Get(ids[0]) != first || !Mathf.Approximately(first.transform.localScale.y, 1.2f))
                    throw new Exception("The same view must reflect the new health");
                SampleMain.Say("SAMPLE views updated");
                await Pause();

                if (!(await shard.Combat.Attack(ids[1], 100)).Ok) throw new Exception("Removal rejected");
                await Pause();
                if (views.Get(ids[1]) != null || second || views.Count != ids.Length - 1)
                    throw new Exception("The removed entity still has a view");
                SampleMain.Say("SAMPLE views removed");
                client.SignOut();
                await Pause();
                if (views.Count != 0 || first) throw new Exception("Views survived sign-out");
                SampleMain.Say("SAMPLE views released");
                Application.Quit(0);
            }
            catch (Exception error)
            {
                SampleMain.Say("SAMPLE failed: " + error);
                Application.Quit(1);
            }
        }

        // Exercise the value-type prediction and playback paths in an IL2CPP player.
        private static void CheckMovement()
        {
            var clock = new FixedStepClock();
            int batches = 0, sent = 0;
            var controls = new InputStream<Vector3, Vector3>((pose, step) => pose + step, batch =>
            {
                batches++;
                sent += batch.Length;
                return Task.CompletedTask;
            });
            var frame = controls.Advance(Vector3.zero, Vector3.right, clock.Advance(.3f, .05));
            if (batches != 1 || sent != 6 || frame.Previous.x != 5 || frame.Current.x != 6)
                throw new Exception("Expected six predicted steps in one upload");
            controls.QueueSnapshot(5, Vector3.right * 4);
            frame = controls.Advance(frame.Current, Vector3.zero, clock.Advance(.025, .05));
            if (frame.Current.x != 5 || frame.Advanced != 0 || batches != 1)
                throw new Exception("Expected a correction between steps");

            var motion = new MotionBuffer<Vector3>();
            motion.Track(1, Vector3.zero, 0);
            motion.Track(2, Vector3.right, .05);
            var (from, to, alpha) = motion.SampleAt(.075, .05);
            if (!Mathf.Approximately(Vector3.Lerp(from, to, alpha).x, .5f))
                throw new Exception("Expected playback between two source ticks");
        }

        private static async Task Pause()
        {
            // Cross LateUpdate and Unity's deferred Destroy even in a headless player.
            await Task.Yield();
            await Task.Yield();
            if (!Application.isBatchMode) await Task.Delay(1900);
        }

        private static void SetHeight(GameObject view, Health health)
        {
            float height = 3f * health.Current / health.Max;
            view.transform.localScale = new Vector3(1.2f, height, 1.2f);
            Vector3 position = view.transform.localPosition;
            position.y = height / 2;
            view.transform.localPosition = position;
        }

        private GameObject Column(Entity entity)
        {
            int slot = (int)(entity.Index % 3);
            var column = Application.isBatchMode ? new GameObject() : GameObject.CreatePrimitive(PrimitiveType.Cube);
            column.name = "Health " + entity;
            column.transform.SetParent(transform, false);
            column.transform.localPosition = new Vector3((slot - 1) * 2, 0, 0);
            if (!Application.isBatchMode) Paint(column, Colors[slot]);
            return column;
        }

        private void Paint(GameObject obj, Color color)
        {
            var renderer = obj.GetComponent<Renderer>();
            renderer.sharedMaterial = _material;
            var properties = new MaterialPropertyBlock();
            properties.SetColor("_Color", color);
            renderer.SetPropertyBlock(properties);
        }

        private void OnDestroy()
        {
            if (_material) Destroy(_material);
        }

        private void SetUpCamera()
        {
            var camera = new GameObject("Camera").AddComponent<Camera>();
            camera.orthographic = true;
            camera.orthographicSize = 3.5f;
            camera.transform.position = new Vector3(5, 6, -12);
            camera.transform.LookAt(new Vector3(0, 1.2f, 0));
            camera.clearFlags = CameraClearFlags.SolidColor;
            camera.backgroundColor = new Color(0.09f, 0.08f, 0.2f);

            _material = new Material(Resources.Load<Shader>("Column"));
            for (int x = -2; x <= 2; x += 2)
            {
                var basePlate = GameObject.CreatePrimitive(PrimitiveType.Cube);
                basePlate.transform.position = new Vector3(x, -0.15f, 0);
                basePlate.transform.localScale = new Vector3(1.8f, 0.3f, 1.8f);
                Paint(basePlate, new Color(0.42f, 0.42f, 0.68f));
            }
        }
    }
}
