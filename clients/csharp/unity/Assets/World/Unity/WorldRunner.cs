#nullable enable
using System;
using System.Net;
using System.Net.Http;
using Cysharp.Net.Http;
using Grpc.Net.Client;
using Grpc.Net.Client.Web;
using UnityEngine;
using WorldEngine.World.Grpc;

namespace WorldEngine.World.Unity
{
    /// <summary>Owns a client and drives its sessions on the Unity thread for the scene's lifetime.</summary>
    public sealed class WorldRunner : MonoBehaviour
    {
        private WorldClient? _client;

        public WorldClient Create(WorldProject project, Func<string, string> address,
            string devPlayer = "local", bool grpcWeb = false, IWorldLoginStore? store = null, Action<string>? openBrowser = null)
        {
            if (_client != null) throw new InvalidOperationException("This runner already has a client.");
            var auth = WorldAuth.ForProject(project, devPlayer, openBrowser ?? Application.OpenURL, store);
            var mode = grpcWeb ? GrpcSessionMode.ServerStreamAndUnary : GrpcSessionMode.Bidirectional;
            return _client = new WorldClient(auth, id => Open(address(id), grpcWeb), mode);
        }

        private static GrpcChannel Open(string address, bool grpcWeb)
        {
            var options = new GrpcChannelOptions { MaxReceiveMessageSize = null, DisposeHttpClient = true };
            if (grpcWeb)
            {
                options.HttpHandler = new GrpcWebHandler(GrpcWebMode.GrpcWeb, new HttpClientHandler());
                options.HttpVersion = HttpVersion.Version11;
            }
            else
            {
                options.HttpHandler = new YetAnotherHttpHandler { Http2Only = true };
            }

            return GrpcChannel.ForAddress(address, options);
        }

        private void Update() => _client?.Poll();
        private void OnDestroy() => _client?.Dispose();
    }
}
