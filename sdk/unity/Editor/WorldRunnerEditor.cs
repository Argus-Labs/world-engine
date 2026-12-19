#nullable enable
using UnityEditor;
using UnityEngine;

namespace WorldEngine.World.Unity.Editor
{
    [CustomEditor(typeof(WorldRunner))]
    internal sealed class WorldRunnerEditor : UnityEditor.Editor
    {
        private int _upload, _download, _jitter;

        public override bool RequiresConstantRepaint() => Application.isPlaying;

        public override void OnInspectorGUI()
        {
            var runner = (WorldRunner)target;
            if (!Application.isPlaying)
            {
                EditorGUILayout.HelpBox("Enter Play mode to inspect connections and simulate latency.", MessageType.Info);
                return;
            }

            var sessions = runner.Sessions;
            if (sessions.Count == 0)
            {
                EditorGUILayout.HelpBox("Waiting for a shard connection.", MessageType.Info);
                return;
            }

            for (int i = 0; i < sessions.Count; i++)
            {
                ManagedSession entry = sessions[i];
                ShardSession session = entry.Session;
                NetworkClock clock = session.Clock;

                EditorGUILayout.Space();
                EditorGUILayout.LabelField(new GUIContent(entry.Label, entry.Label), EditorStyles.boldLabel);
                EditorGUILayout.LabelField("Connection", session.Status.ToString());
                if (!string.IsNullOrEmpty(session.SessionId))
                {
                    EditorGUILayout.LabelField("Session ID", session.SessionId);
                }

                EditorGUILayout.LabelField("Server tick", $"{session.Tick} at {session.TickRate} Hz");
                EditorGUILayout.LabelField("Estimated tick", clock.EstimatedTick.ToString());
                EditorGUILayout.LabelField("Command latency", $"{clock.CommandLatencyMs:F1} ms");
                EditorGUILayout.LabelField("Arrival jitter", $"{clock.JitterMs:F1} ms");
                EditorGUILayout.LabelField("Pending commands", session.PendingCommands.ToString());
                EditorGUILayout.LabelField("Inbound queue", $"{session.InboundMessages} messages");
                EditorGUILayout.LabelField("Oldest message", $"{session.InboundAge.TotalMilliseconds:F1} ms");
                EditorGUILayout.LabelField("Received", EditorUtility.FormatBytes(session.ReceivedBytes));
                EditorGUILayout.LabelField("Commands sent", EditorUtility.FormatBytes(session.CommandBytes));
            }

            EditorGUILayout.Space();
            EditorGUILayout.LabelField("Simulate on connected shards", EditorStyles.boldLabel);
            _upload = EditorGUILayout.IntSlider("Upload (ms)", _upload, 0, 2000);
            _download = EditorGUILayout.IntSlider("Download (ms)", _download, 0, 2000);
            _jitter = EditorGUILayout.IntSlider("Jitter (±ms)", _jitter, 0, 500);
            using (new EditorGUILayout.HorizontalScope())
            {
                if (GUILayout.Button("Apply")) Apply(runner);
                if (GUILayout.Button("Reset"))
                {
                    _upload = _download = _jitter = 0;
                    Apply(runner);
                }

                if (GUILayout.Button("Disconnect"))
                {
                    for (int i = 0; i < sessions.Count; i++)
                    {
                        sessions[i].Session.SimulateDisconnect();
                    }
                }
            }
        }

        private void Apply(WorldRunner runner)
        {
            var sessions = runner.Sessions;
            for (int i = 0; i < sessions.Count; i++)
            {
                sessions[i].Session.SimulateLatency(_upload, _download, _jitter);
            }
        }
    }
}
