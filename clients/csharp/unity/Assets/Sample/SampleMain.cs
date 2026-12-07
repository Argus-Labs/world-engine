using System;
using UnityEngine;

namespace WorldEngine.Cardinal.UnitySample
{
    /// <summary>
    /// Where the sample player starts. Its command line says what it does, so that a test can run
    /// it with no window (<c>-batchmode -nographics</c>) and read what it did from its log:
    /// <list type="bullet">
    /// <item><c>-cardinalHost http://127.0.0.1:PORT [-cardinalPlayer NAME] [-cardinalStream open|subscribe]</c>
    /// connects to a shard that serves the ShatterMark sample, awaits a command and watches a table
    /// (<see cref="LiveSample"/>, which says what the two streams are).</item>
    /// <item><c>-cardinalHost ... -cardinalEnd replaced|flooded</c> sends until the shard ends the
    /// session, and reports what the session and its transport made of the end
    /// (<see cref="EndedSample"/>).</item>
    /// <item><c>-cardinalBench DIRECTORY</c> applies the recorded frames of the golden corpus in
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
            string? bench = Argument("-cardinalBench");
            string? host = Argument("-cardinalHost");

            if (bench != null)
            {
                Application.Quit(BenchRunner.Run(bench));
            }
            else if (host != null && Argument("-cardinalEnd") is string end)
            {
                var sample = new GameObject("Cardinal ended sample");
                UnityEngine.Object.DontDestroyOnLoad(sample);
                sample.AddComponent<EndedSample>().Begin(host, Argument("-cardinalPlayer") ?? "unity", Argument("-cardinalStream") != "subscribe", end);
            }
            else if (host != null)
            {
                var sample = new GameObject("Cardinal sample");
                UnityEngine.Object.DontDestroyOnLoad(sample);
                sample.AddComponent<LiveSample>().Begin(host, Argument("-cardinalPlayer") ?? "unity", Argument("-cardinalStream") != "subscribe");
            }
            else
            {
                Say("SAMPLE nothing to do: start the player with -cardinalHost ADDRESS or -cardinalBench DIRECTORY");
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
