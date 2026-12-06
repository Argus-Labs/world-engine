using System;
using System.Globalization;
using System.Net;
using System.Net.Http;
using System.Threading.Tasks;
using Cysharp.Net.Http;
using Grpc.Core;
using Grpc.Net.Client;
using Grpc.Net.Client.Web;
using Shard.Combat;
using UnityEngine;
using WorldEngine.Cardinal.Grpc;

namespace WorldEngine.Cardinal.UnitySample
{
    /// <summary>
    /// A game's client in its smallest form: the generated ShatterMark client on a session, the
    /// session on a <see cref="GrpcTransport"/>, and a <c>MonoBehaviour</c> that polls the session
    /// once per frame. It connects, waits for the baseline, watches one row of the Health table,
    /// attacks another target and awaits the reply, and is done once the watched row has changed
    /// under somebody else's hand.
    /// </summary>
    /// <remarks>
    /// The session reaches the shard in one of the session service's two forms:
    /// <list type="bullet">
    /// <item><c>SessionService.Open</c>, one bidirectional stream, which needs HTTP/2. Unity's own
    /// <see cref="HttpClientHandler"/> does not carry it, so the channel gets
    /// <see cref="YetAnotherHttpHandler"/>, Cysharp's HTTP/2 client for Unity, which
    /// Packages/manifest.json brings in and which works through a native library. This is what
    /// the sample does unless told otherwise. It has been run on Linux x64 without TLS only.</item>
    /// <item><c>Subscribe</c> and <c>Send</c> as gRPC-Web over HTTP/1.1, a server stream and unary
    /// calls, which Unity's own handler does carry: for a game that will not ship a native
    /// library, or a platform that has none. <c>-cardinalStream subscribe</c> asks for it.</item>
    /// </list>
    /// Nothing but the channel and the transport's mode differs between the two.
    /// </remarks>
    internal sealed class LiveSample : MonoBehaviour
    {
        /// <summary>How long the sample waits, in seconds, before it gives up.</summary>
        private const float Patience = 45;

        private CombatShard _shard = null!;
        private GrpcChannel _channel = null!;
        private GrpcTransport _transport = null!;
        private IDisposable? _watch;
        private float _deadline;
        private bool _playing;
        private bool _over;

        private Entity _watched;
        private int _watchedAtFirst = -1;
        private int _watchedNow = -1;
        private bool _answered;

        /// <summary>
        /// Connects to the shard at the address as the player: on the one bidirectional stream when
        /// <paramref name="open"/> is set, and by Subscribe and Send otherwise.
        /// </summary>
        public void Begin(string address, string player, bool open)
        {
            // A batch-mode player draws nothing and would otherwise spin as fast as it can.
            Application.targetFrameRate = 60;
            Application.runInBackground = true;
            _deadline = Time.realtimeSinceStartup + Patience;

            var options = new GrpcChannelOptions { MaxReceiveMessageSize = null, DisposeHttpClient = true };
            if (open)
            {
                // The shard's port speaks HTTP/2 without TLS, which a handler has to be told.
                options.HttpHandler = new YetAnotherHttpHandler { Http2Only = true };
            }
            else
            {
                options.HttpHandler = new GrpcWebHandler(GrpcWebMode.GrpcWeb, new HttpClientHandler());
                options.HttpVersion = HttpVersion.Version11;
            }

            _channel = GrpcChannel.ForAddress(address, options);

            // The development authenticator of the host takes the player's name from this header.
            GrpcSessionMode mode = open ? GrpcSessionMode.Bidirectional : GrpcSessionMode.ServerStreamAndUnary;
            _transport = new GrpcTransport(_channel, mode, new Metadata { { "x-player-id", player } });

            _shard = new CombatShard();
            _shard.Session.StatusChanged += status => SampleMain.Say("SAMPLE status " + status);
            SampleMain.Say("SAMPLE player: " + SampleMain.Player);
            SampleMain.Say(
                "SAMPLE connecting to " + address + " as " + player + ", "
                + (open ? "SessionService.Open on HTTP/2" : "SessionService.Subscribe and Send as gRPC-Web on HTTP/1.1"));
            _shard.Session.Connect(_transport);
        }

        private void Update()
        {
            if (_over)
            {
                return;
            }

            try
            {
                // Everything the session does, it does here: frames are applied, handlers run and
                // awaited commands complete on the main thread.
                ShardSession session = _shard.Session;
                session.Poll();

                if (!_playing && session.Status == SessionStatus.Live)
                {
                    _playing = true;
                    Play();
                }

                if (_answered && _watchedNow != _watchedAtFirst)
                {
                    Finish();
                }
                else if (session.Status == SessionStatus.Faulted || session.Status == SessionStatus.Refused
                    || session.Status == SessionStatus.Disconnected || session.Status == SessionStatus.Superseded)
                {
                    Fail("the session is " + session.Status + " (" + session.FaultReason + session.HelloMessage + "), the stream ended with "
                        + _transport.End + " (" + _transport.EndStatus + ")");
                }
                else if (Time.realtimeSinceStartup > _deadline)
                {
                    Fail("waited " + Patience + " s; the session is " + session.Status + ", its state is of tick " + session.State.Tick
                        + ", answered=" + _answered + ", the watched row holds " + _watchedNow);
                }
            }
            catch (Exception failure)
            {
                Fail(failure.ToString());
            }
        }

        /// <summary>Runs once, when the baseline is complete.</summary>
        private void Play()
        {
            ShardSession session = _shard.Session;
            Table<Health> health = _shard.State.Table<Health>();
            SampleMain.Say(
                "SAMPLE live streamEpoch=" + session.StreamEpoch + " tickRate=" + session.TickRate + " tick=" + _shard.State.Tick
                + " schemaMatches=" + session.SchemaMatches + " healthRows=" + health.Count);

            // The two targets with the lowest IDs: one to attack, one to watch.
            Entity[] targets = health.Entities.ToArray();
            Array.Sort(targets);
            if (targets.Length < 2)
            {
                Fail("the shard has " + targets.Length + " targets; the sample needs two");
                return;
            }

            Entity attacked = targets[0];
            _watched = targets[1];

            health.Updated += (Entity entity, in Health before, in Health now) =>
                SampleMain.Say("SAMPLE table Health: entity " + entity + " " + before.Current + " -> " + now.Current + " at tick " + _shard.State.Tick);
            _shard.Combat.DamageDealt += dealt =>
                SampleMain.Say("SAMPLE event DamageDealt: entity " + dealt.Target + " amount " + dealt.Amount);

            // A watch starts with the row as it is and runs again whenever it changes.
            _watch = _shard.State.Watch<Health>(_watched, row =>
            {
                if (_watchedAtFirst < 0)
                {
                    _watchedAtFirst = row.Current;
                }

                _watchedNow = row.Current;
                SampleMain.Say("SAMPLE watch: entity " + _watched + " has " + row.Current + " of " + row.Max + " at tick " + _shard.State.Tick);
            });

            _ = AttackAndLook(attacked);
        }

        /// <summary>
        /// Awaits a command the way a game does. The reply comes in the tick frame that carries the
        /// command's effects, after they are applied: the row has changed when the await returns.
        /// </summary>
        private async Task AttackAndLook(Entity target)
        {
            try
            {
                _shard.State.TryGet(target, out Health before);
                SampleMain.Say("SAMPLE command Attack: entity " + target + " (has " + before.Current + ") amount 10, sent at tick " + _shard.State.Tick);

                Result result = await _shard.Combat.Attack(target, 10);

                _shard.State.TryGet(target, out Health after);
                SampleMain.Say(
                    "SAMPLE reply: " + result + " code=" + ((int)result.Code).ToString(CultureInfo.InvariantCulture)
                    + ", entity " + target + " has " + after.Current + " at tick " + _shard.State.Tick);

                if (!result.Ok || after.Current != before.Current - 10)
                {
                    Fail("the attack did not land before its reply");
                    return;
                }

                _answered = true;
            }
            catch (Exception failure)
            {
                Fail(failure.ToString());
            }
        }

        private void Finish()
        {
            var json = new JsonWriter();
            _shard.State.WriteJson(json);
            SampleMain.Say("SAMPLE state " + json);
            SampleMain.Say("SAMPLE done");
            Quit(0);
        }

        private void Fail(string why)
        {
            if (_over)
            {
                return;
            }

            SampleMain.Say("SAMPLE failed: " + why.Replace('\n', ' '));
            Quit(1);
        }

        private void Quit(int code)
        {
            _over = true;
            _watch?.Dispose();
            _shard.Session.Close();
            _channel.Dispose();
            Application.Quit(code);
        }
    }
}
