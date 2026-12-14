using System;
using UnityEngine;
using Shard.Combat;

namespace WorldEngine.World.UnitySample
{
    /// <summary>
    /// Where the sample player starts. Its command line says what it does, so that a test can run
    /// it with no window (<c>-batchmode -nographics</c>) and read what it did from its log:
    /// <list type="bullet">
    /// <item><c>-worldHost http://127.0.0.1:PORT [-worldPlayer NAME] [-worldStream open|subscribe]</c>
    /// connects to a shard that serves the ShatterMark sample, awaits a command and watches a table
    /// (<see cref="LiveSample"/>, which says what the two streams are).</item>
    /// <item><c>-worldHost ... -worldEnd replaced|flooded</c> sends until the shard ends the
    /// session, and reports what the session and its transport made of the end
    /// (<see cref="EndedSample"/>).</item>
    /// <item><c>-worldBench DIRECTORY</c> applies the recorded frames of the golden corpus in
    /// that directory and reports what they allocate (<see cref="BenchRunner"/>).</item>
    /// </list>
    /// Every line it reports starts with SAMPLE or BENCH. It exits with 0 when all went as it
    /// should, and with 1 otherwise.
    /// </summary>
    public static class SampleMain
    {
        [RuntimeInitializeOnLoadMethod(RuntimeInitializeLoadType.AfterSceneLoad)]
        private static void Start()
        {
            string? bench = Argument("-worldBench");
            string? host = Argument("-worldHost");

            if (bench != null)
            {
                Application.Quit(BenchRunner.Run(bench));
            }
            else if (host != null && Array.IndexOf(Environment.GetCommandLineArgs(), "-worldViews") >= 0)
            {
                new GameObject("World views").AddComponent<ViewSample>().Begin(host);
            }
            else if (host != null && Argument("-worldEnd") is string end)
            {
                var sample = new GameObject("World ended sample");
                UnityEngine.Object.DontDestroyOnLoad(sample);
                sample.AddComponent<EndedSample>().Begin(host, Argument("-worldPlayer") ?? "unity", Argument("-worldStream") != "subscribe", end);
            }
            else if (host != null)
            {
                var sample = new GameObject("World sample");
                UnityEngine.Object.DontDestroyOnLoad(sample);
                var project = Argument("-worldAuthUrl") is string authUrl
                    ? new WorldProject(Argument("-worldGameId") ?? "", authUrl)
                    : CombatShard.Project;
                sample.AddComponent<LiveSample>().Begin(host, Argument("-worldPlayer") ?? "unity",
                    Argument("-worldStream") != "subscribe", project);
            }
            else
            {
                Say("SAMPLE nothing to do: start the player with -worldHost ADDRESS or -worldBench DIRECTORY");
                Application.Quit(2);
            }
        }

        /// <summary>Which player this is: the editor it was built with, and the build as PlayerBuild described it.</summary>
        public static string Player =>
            "Unity " + Application.unityVersion + ", "
#if ENABLE_IL2CPP
            + "an IL2CPP player"
#else
            + "not an IL2CPP player"
#endif
            + " (" + Application.version + ")";

        /// <summary>Writes one line to the player's log, bare: no stack trace follows it.</summary>
        public static void Say(string line) => Console.WriteLine(line);

        /// <summary>The value that follows a name on the command line.</summary>
        private static string? Argument(string name)
        {
            string[] arguments = Environment.GetCommandLineArgs();
            for (int i = 0; i + 1 < arguments.Length; i++)
            {
                if (arguments[i] == name)
                {
                    return arguments[i + 1];
                }
            }

            return null;
        }
    }
}
