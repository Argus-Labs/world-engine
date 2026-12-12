using System;
using System.Globalization;
using System.Net;
using System.Net.Http;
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
    /// A client whose session the shard ends while it sends, for the player tests of the shard's
    /// goodbye: it connects as <see cref="LiveSample"/> does, and from its baseline on keeps
    /// commands on their way, or, with <c>flooded</c>, sends more of them to a tick than the shard
    /// holds. When the session has ended it reports what the session made of the end, and what the
    /// transport did with the stream after it, and quits. It never connects again: what it would
    /// be allowed to do is in what it reports.
    /// </summary>
    /// <remarks>
    /// The test ends the session: with <c>replaced</c> it opens a newer session of the player's
    /// identity once the player reports that it sends; with <c>flooded</c> the shard it starts
    /// holds few commands of one session. The transport closes its half of an <c>Open</c> stream
    /// when it sees the shard's goodbye, which on <see cref="YetAnotherHttpHandler"/> is the one
    /// thing a test outside Unity cannot show: the shard's counters say whether the half arrived
    /// closed.
    /// </remarks>
    internal sealed class EndedSample : MonoBehaviour
    {
        /// <summary>How long the sample waits, in seconds, before it gives up.</summary>
        private const float Patience = 45;

        /// <summary>How long it waits after the end of the session for its transport to finish the stream.</summary>
        private const float Settle = 10;

        /// <summary>How many commands it keeps on their way while it waits to be replaced.</summary>
        private const int Pressure = 32;

        private CombatShard _shard = null!;
        private GrpcChannel _channel = null!;
        private GrpcTransport _transport = null!;
        private bool _flood;
        private float _deadline;
        private float _ended = -1;
        private bool _sending;
        private bool _over;
        private int _sent;
        private int _failedSuperseded;

        /// <summary>
        /// Connects to the shard at the address as the player, on the stream <paramref name="open"/>
        /// names, and sends until the session ends the way <paramref name="end"/> says.
        /// </summary>
        public void Begin(string address, string player, bool open, string end)
        {
            Application.targetFrameRate = 60;
            Application.runInBackground = true;
            _deadline = Time.realtimeSinceStartup + Patience;
            _flood = end == "flooded";

            var options = new GrpcChannelOptions { MaxReceiveMessageSize = null, DisposeHttpClient = true };
            if (open)
            {
                options.HttpHandler = new YetAnotherHttpHandler { Http2Only = true };
            }
            else
            {
                options.HttpHandler = new GrpcWebHandler(GrpcWebMode.GrpcWeb, new HttpClientHandler());
                options.HttpVersion = HttpVersion.Version11;
            }

            _channel = GrpcChannel.ForAddress(address, options);
            GrpcSessionMode mode = open ? GrpcSessionMode.Bidirectional : GrpcSessionMode.ServerStreamAndUnary;
            _transport = new GrpcTransport(_channel, mode, new Metadata { { "x-player-id", player } });

            _shard = new CombatShard();
            _shard.Session.StatusChanged += status => SampleMain.Say("SAMPLE status " + status);
            _shard.Session.GoodbyeReceived += goodbye => SampleMain.Say("SAMPLE goodbye " + goodbye.Reason + ": " + goodbye.Message);
            SampleMain.Say("SAMPLE player: " + SampleMain.Player);
            SampleMain.Say("SAMPLE connecting to " + address + " as " + player + " on " + (open ? "Open" : "Subscribe and Send") + ", to be " + end);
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
                ShardSession session = _shard.Session;
                session.Poll();

                if (session.Status == SessionStatus.Live)
                {
                    Send(session);
                }
                else if (_sending && _ended < 0)
                {
                    // The session ended at the goodbye, or at the end of the stream: the transport
                    // may still be closing its half and reading the stream's end.
                    _ended = Time.realtimeSinceStartup;
                }

                if (_ended >= 0 && (_transport.IsClosed || Time.realtimeSinceStartup > _ended + Settle))
                {
                    Report(session);
                }
                else if (Time.realtimeSinceStartup > _deadline)
                {
                    Fail("waited " + Patience + " s; the session is " + session.Status + ", sent=" + _sent);
                }
            }
            catch (Exception failure)
            {
                Fail(failure.ToString());
            }
        }

        /// <summary>Keeps commands on their way, which the game rejects: a target nobody has.</summary>
        private void Send(ShardSession session)
        {
            if (!_sending)
            {
                _sending = true;
                SampleMain.Say("SAMPLE sending");
            }

            int burst = _flood ? 64 : Math.Max(0, Pressure - session.PendingCommands);
            for (int i = 0; i < burst && session.Status == SessionStatus.Live; i++)
            {
                _sent++;
                _ = Attack();
            }
        }

        private async System.Threading.Tasks.Task Attack()
        {
            Result result = await _shard.Combat.Attack(new Entity(999, 1), 1);
            if (result.Code == ResultCode.Superseded)
            {
                _failedSuperseded++;
            }
        }

        private void Report(ShardSession session)
        {
            Goodbye? goodbye = session.LastGoodbye;
            SampleMain.Say(
                "SAMPLE ended status=" + session.Status + " end=" + session.LastStreamEnd
                + " goodbye=" + (goodbye.HasValue ? goodbye.Value.Reason.ToString() : "none")
                + " mayReconnect=" + session.MayReconnect
                + " sent=" + _sent.ToString(CultureInfo.InvariantCulture)
                + " failedSuperseded=" + _failedSuperseded.ToString(CultureInfo.InvariantCulture)
                + " waiting=" + session.PendingCommands.ToString(CultureInfo.InvariantCulture));
            SampleMain.Say(
                "SAMPLE transport closed=" + _transport.IsClosed + " end=" + _transport.End
                + " status=" + _transport.EndStatus.StatusCode + " goodbye=" + (_transport.Goodbye.HasValue ? _transport.Goodbye.Value.Reason.ToString() : "none"));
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
            _shard.Session.Close();
            _channel.Dispose();
            Application.Quit(code);
        }
    }
}
