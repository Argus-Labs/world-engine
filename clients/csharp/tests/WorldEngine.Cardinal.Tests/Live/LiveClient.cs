using System;
using System.Collections.Generic;
using System.Diagnostics;
using System.Net;
using System.Net.Http;
using System.Threading;
using System.Threading.Tasks;
using Grpc.Core;
using Grpc.Net.Client;
using Grpc.Net.Client.Web;
using NUnit.Framework;
using Shard.Combat;
using WorldEngine.Cardinal.Grpc;

namespace WorldEngine.Cardinal.Tests.Live
{
    /// <summary>How a live test's session reaches the shard.</summary>
    public enum Carrier
    {
        /// <summary>SessionService.Open, one bidirectional stream, on HTTP/2.</summary>
        Http2Open,

        /// <summary>SessionService.Subscribe and Send, on HTTP/2.</summary>
        Http2SubscribeAndSend,

        /// <summary>
        /// Subscribe and Send as gRPC-Web on HTTP/1.1: what a client has whose HTTP stack speaks no
        /// HTTP/2, such as Unity's own.
        /// </summary>
        GrpcWebSubscribeAndSend,
    }

    /// <summary>
    /// One instance of a game's client in a live test: a session of the generated ShatterMark client
    /// over <see cref="GrpcTransport"/>, driven from the test's thread the way a game drives it from
    /// its main loop.
    /// </summary>
    internal sealed class LiveClient : IDisposable
    {
        public static readonly TimeSpan Patience = TimeSpan.FromSeconds(20);

        private readonly Carrier _carrier;
        private readonly string? _identity;
        private readonly List<GrpcChannel> _channels = new List<GrpcChannel>();

        /// <summary>
        /// Makes a client that calls as the identity: the player a shard in DEV auth mode reads from
        /// the <c>x-player-id</c> header. An empty identity sends the header with nothing in it, and
        /// null sends no header at all: the shard can name neither caller.
        /// </summary>
        public LiveClient(Carrier carrier, string? identity)
        {
            _carrier = carrier;
            _identity = identity;
            Shard = new CombatShard();
        }

        /// <summary>The client, as generated code makes it.</summary>
        public CombatShard Shard { get; }

        public ShardSession Session => Shard.Session;

        /// <summary>The transport of the session's current stream.</summary>
        public GrpcTransport Transport { get; private set; } = null!;

        public Table<Health> Health => Shard.State.Table<Health>();

        /// <summary>Opens a stream to the shard at the address, and hands it to the session.</summary>
        public void Connect(string address)
        {
            Transport = Open(address);
            Session.Connect(Transport);
        }

        /// <summary>
        /// Opens a stream on a channel somebody else owns, and hands it to the session: on HTTP/2
        /// the stream then shares a connection with the channel's other calls.
        /// </summary>
        public void Connect(GrpcChannel channel)
        {
            Transport = Open(channel);
            Session.Connect(Transport);
        }

        /// <summary>Opens a stream without handing it to the session.</summary>
        public GrpcTransport Open(string address)
        {
            GrpcChannel channel = Channel(_carrier, address);
            _channels.Add(channel);
            return Open(channel);
        }

        /// <summary>Opens a stream on the channel without handing it to the session.</summary>
        public GrpcTransport Open(GrpcChannel channel)
        {
            GrpcSessionMode mode = _carrier == Carrier.Http2Open ? GrpcSessionMode.Bidirectional : GrpcSessionMode.ServerStreamAndUnary;
            return new GrpcTransport(channel, mode, Credentials(_identity));
        }

        /// <summary>The headers a caller of the identity sends with every call.</summary>
        public static Metadata Credentials(string? identity) =>
            identity == null ? new Metadata() : new Metadata { { "x-player-id", identity } };

        /// <summary>A channel to the shard at the address, as the carrier has it.</summary>
        public static GrpcChannel Channel(Carrier carrier, string address)
        {
            HttpMessageHandler handler = new SocketsHttpHandler
            {
                // A peer that vanished is noticed by pings, not by waiting for data.
                KeepAlivePingDelay = TimeSpan.FromSeconds(5),
                KeepAlivePingTimeout = TimeSpan.FromSeconds(5),
            };

            var options = new GrpcChannelOptions { MaxReceiveMessageSize = null };
            if (carrier == Carrier.GrpcWebSubscribeAndSend)
            {
                handler = new GrpcWebHandler(GrpcWebMode.GrpcWeb, handler);
                options.HttpVersion = HttpVersion.Version11;
                options.HttpVersionPolicy = HttpVersionPolicy.RequestVersionExact;
            }

            options.HttpHandler = handler;

            return GrpcChannel.ForAddress(address, options);
        }

        /// <summary>Connects and polls until the baseline is complete.</summary>
        public void GoLive(string address)
        {
            Connect(address);
            PollUntil(() => Session.Status == SessionStatus.Live, "the session is live");
        }

        /// <summary>Connects on a channel somebody else owns and polls until the baseline is complete.</summary>
        public void GoLive(GrpcChannel channel)
        {
            Connect(channel);
            PollUntil(() => Session.Status == SessionStatus.Live, "the session is live");
        }

        /// <summary>
        /// Polls the session, as a game does once per frame, until the condition holds. It fails the
        /// test when the condition does not come to hold in time.
        /// </summary>
        public void PollUntil(Func<bool> condition, string what)
        {
            var clock = Stopwatch.StartNew();
            while (true)
            {
                Session.Poll();
                if (condition())
                {
                    return;
                }

                if (clock.Elapsed > Patience)
                {
                    Assert.Fail(
                        "waited " + Patience.TotalSeconds + " s for: " + what + ". The session is " + Session.Status
                        + (Session.Status == SessionStatus.Faulted ? " (" + Session.FaultReason + ")" : "")
                        + ", its state is of tick " + Session.State.Tick + ", " + Session.PendingCommands
                        + " commands wait, and the stream ended with " + Transport.End + " (" + Transport.EndStatus + ")");
                }

                Thread.Sleep(1);
            }
        }

        /// <summary>Polls until the command has its outcome.</summary>
        public Result Await(Task<Result> command)
        {
            PollUntil(() => command.IsCompleted, "a command's outcome");
            return command.Result;
        }

        /// <summary>The state as canonical JSON, from its tables on: what does not depend on the tick.</summary>
        public string StateJson() => WithoutTick(Json());

        public static string WithoutTick(string state)
        {
            int tables = state.IndexOf("\"tables\":", StringComparison.Ordinal);
            Assert.That(tables, Is.GreaterThan(0), "not a state: " + state);
            return state.Substring(tables);
        }

        private string Json()
        {
            var json = new JsonWriter();
            Session.State.WriteJson(json);
            return json.ToString();
        }

        public void Dispose()
        {
            Session.Close();
            foreach (GrpcChannel channel in _channels)
            {
                channel.Dispose();
            }
        }
    }
}
