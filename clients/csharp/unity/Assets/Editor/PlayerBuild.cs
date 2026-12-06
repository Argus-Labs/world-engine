using System;
using System.IO;
using UnityEditor;
using UnityEditor.Build;
using UnityEditor.Build.Reporting;
using UnityEditor.SceneManagement;
using UnityEngine;

namespace WorldEngine.Cardinal.UnitySample.Editor
{
    /// <summary>
    /// Builds the sample as a Linux standalone IL2CPP player, from the command line:
    /// <code>
    /// Unity -batchmode -nographics -quit -projectPath clients/csharp/unity -buildTarget StandaloneLinux64
    ///     -executeMethod WorldEngine.Cardinal.UnitySample.Editor.PlayerBuild.Build
    ///     -playerOutput /somewhere/cardinal-sample [-playerDevelopment true] [-playerCodeGeneration size]
    /// </code>
    /// The project checks in no settings, so every setting the player depends on is set here.
    /// <c>-playerCodeGeneration size</c> asks IL2CPP for its smaller code, which shares one body
    /// between all the types a generic is used with; the default is its faster code.
    /// </summary>
    public static class PlayerBuild
    {
        private const string Generated = "Assets/Generated";
        private const string Scene = Generated + "/Empty.unity";

        public static void Build()
        {
            string output = Argument("-playerOutput") ?? Path.GetFullPath("Build/cardinal-sample");
            bool development = Argument("-playerDevelopment") == "true";
            Il2CppCodeGeneration generation =
                Argument("-playerCodeGeneration") == "size" ? Il2CppCodeGeneration.OptimizeSize : Il2CppCodeGeneration.OptimizeSpeed;

            // The player needs a scene to start in and nothing in it: SampleMain starts by itself.
            Directory.CreateDirectory(Generated);
            EditorSceneManager.SaveScene(EditorSceneManager.NewScene(NewSceneSetup.EmptyScene, NewSceneMode.Single), Scene);

            NamedBuildTarget standalone = NamedBuildTarget.Standalone;
            PlayerSettings.SetScriptingBackend(standalone, ScriptingImplementation.IL2CPP);
            PlayerSettings.SetApiCompatibilityLevel(standalone, ApiCompatibilityLevel.NET_Standard);
            PlayerSettings.SetIl2CppCompilerConfiguration(standalone, Il2CppCompilerConfiguration.Release);
            PlayerSettings.SetIl2CppCodeGeneration(standalone, generation);

            // The least stripping IL2CPP allows, which leaves the assemblies that are neither
            // Unity's nor .NET's whole. It is the only level the sample has been built at: whether
            // the gRPC libraries need a link.xml at a higher one is not known.
            PlayerSettings.SetManagedStrippingLevel(standalone, ManagedStrippingLevel.Minimal);
            PlayerSettings.runInBackground = true;

            // The player says in its log which build it is: its version is the build's description.
            PlayerSettings.companyName = "World Engine";
            PlayerSettings.productName = "Cardinal Sample";
            PlayerSettings.bundleVersion = "IL2CPP " + generation + ", stripping Minimal, " + (development ? "development" : "release");

            var options = new BuildPlayerOptions
            {
                scenes = new[] { Scene },
                locationPathName = output,
                target = BuildTarget.StandaloneLinux64,
                subtarget = (int)StandaloneBuildSubtarget.Player,
                options = development ? BuildOptions.Development : BuildOptions.None,
            };

            BuildSummary summary = BuildPipeline.BuildPlayer(options).summary;
            Debug.Log(
                "cardinal sample build: " + summary.result + ", " + summary.totalErrors + " errors, "
                + summary.totalTime.TotalSeconds.ToString("F0") + " s, " + summary.totalSize + " bytes, "
                + PlayerSettings.GetScriptingBackend(standalone) + " " + PlayerSettings.GetIl2CppCodeGeneration(standalone)
                + ", stripping " + PlayerSettings.GetManagedStrippingLevel(standalone)
                + (development ? ", development" : ", release") + ", " + summary.outputPath);
            EditorApplication.Exit(summary.result == BuildResult.Succeeded ? 0 : 1);
        }

        private static string Argument(string name)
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
