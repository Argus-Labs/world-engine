using System;
using System.Diagnostics;
using System.Net;
using System.Net.Http;
using System.Threading;
using System.Threading.Tasks;
using Grpc.Net.Client;
using NUnit.Framework;
using Shard.Combat;
using WorldEngine.World.Grpc;

namespace WorldEngine.World.Tests.Live
{
    [Category("Live"), NonParallelizable]
    public class WorldClientTests
    {
        private static void Pump(WorldClient client, Func<bool> done)
        {
            var timeout = Stopwatch.StartNew();
            while (!done())
            {
                client.Poll();
                if (timeout.Elapsed > TimeSpan.FromSeconds(15)) Assert.Fail("Timed out waiting for WorldClient");
                Thread.Sleep(1);
            }
        }

        private static T Wait<T>(WorldClient client, Task<T> task)
        {
            Pump(client, () => task.IsCompleted);
            return task.GetAwaiter().GetResult();
        }

        [Test]
        public void ConnectWaitsForStateAndRecoversTheSameBindingAfterRestart()
        {
            using var host = LiveHost.Start();
            using var client = new WorldClient(WorldAuth.DevPlayer("lee"), id =>
            {
                Assert.That(id, Is.EqualTo("combat"));
                return GrpcChannel.ForAddress(host.Address);
            });
            Assert.That(Wait(client, client.SignInAsync()).Id, Is.EqualTo("lee"));
            var connect = client.ConnectAsync<CombatShard>();
            Assert.That(connect.IsCompleted, Is.False);
            var shard = Wait(client, connect);
            Assert.That(shard.State.Ready, Is.True);
            Assert.That(shard.State.Table<Health>().Count, Is.EqualTo(3));
            Assert.That(Wait(client, client.ConnectAsync<CombatShard>()), Is.SameAs(shard));
            var epoch = shard.Session.StreamEpoch;
            host.Restart();
            Pump(client, () => shard.Session.Status == SessionStatus.Live && shard.Session.StreamEpoch != epoch);
            var entity = shard.State.Table<Health>().Entities[0];
            Assert.That(Wait(client, shard.Combat.Attack(entity, 1)).Ok, Is.True);
            var pending = shard.Combat.Attack(entity, 1);
            client.SignOut();
            Assert.That(pending.Result.Code, Is.EqualTo(ResultCode.Closed));
            Assert.That(shard.Session.ReconnectToken.IsEmpty, Is.True);
            Assert.That(shard.State.Ready, Is.False);
            Assert.That(shard.State.Table<Health>().Count, Is.Zero);
            Assert.That(client.Account, Is.Null);
        }

        [Test]
        public void TheFirstInterruptionReopensOnTheNextPollAndRetainsTheBinding()
        {
            using var host = LiveHost.Start();
            int opened = 0;
            using var client = new WorldClient(WorldAuth.DevPlayer("lee"), _ =>
            {
                opened++;
                return GrpcChannel.ForAddress(host.Address);
            }) { RequestTimeout = TimeSpan.FromSeconds(5) };
            Wait(client, client.SignInAsync());
            var shard = Wait(client, client.ConnectAsync<CombatShard>());
            Assert.That(shard.Session.RequestTimeout, Is.EqualTo(TimeSpan.FromSeconds(5)));
            shard.Session.SimulateDisconnect();
            Pump(client, () => shard.Session.Status == SessionStatus.Disconnected);
            client.Poll();
            Assert.That(opened, Is.EqualTo(2));
            Pump(client, () => shard.Session.Status == SessionStatus.Live);
            Assert.That(Wait(client, client.ConnectAsync<CombatShard>()), Is.SameAs(shard));
        }

        [Test]
        public void ReplacedSessionDoesNotFightItsReplacement()
        {
            using var host = LiveHost.Start();
            using var first = new WorldClient(WorldAuth.DevPlayer("lee"), host.Address);
            using var second = new WorldClient(WorldAuth.DevPlayer("lee"), host.Address);
            Wait(first, first.SignInAsync());
            Wait(second, second.SignInAsync());
            var old = Wait(first, first.ConnectAsync<CombatShard>());
            var current = Wait(second, second.ConnectAsync<CombatShard>());
            Pump(first, () => old.Session.Status == SessionStatus.Closed);
            for (int i = 0; i < 10; i++) first.Poll();
            Assert.That(host.Stats()["opened"], Is.EqualTo(2));
            Assert.That(current.Session.Status, Is.EqualTo(SessionStatus.Live));
        }

        private sealed class Store : IWorldLoginStore
        {
            public string? Login;
            public string? Load(string origin, string gameId) => Login;
            public void Save(string origin, string gameId, string? sessionToken) => Login = sessionToken;
        }

        [Test]
        public void BrowserLoginIsRestoredAndSwitchingAccountStartsFresh()
        {
            using var host = LiveHost.Start(50, "-test-argus");
            var project = new WorldProject("example/combat", host.AuthUrl);
            var store = new Store();
            int opened = 0;
            WorldClient Start() => new WorldClient(WorldAuth.ForProject(project, "unused", url =>
            {
                Assert.That(url, Is.EqualTo("https://example.invalid/login"));
                opened++;
            }, store), host.Address);

            using (var first = Start())
            {
                Assert.That(Wait(first, first.SignInAsync()).Id, Is.EqualTo("player-1"));
                Assert.That(Wait(first, first.ConnectAsync<CombatShard>()).State.Ready, Is.True);
            }

            using var client = Start();
            Assert.That(Wait(client, client.SignInAsync()).Id, Is.EqualTo("player-1"));
            Assert.That(opened, Is.EqualTo(1));
            var old = Wait(client, client.ConnectAsync<CombatShard>());
            client.SignOut();
            Assert.That(store.Login, Is.Null);
            Assert.That(Wait(client, client.SignInAsync()).Id, Is.EqualTo("player-2"));
            var current = Wait(client, client.ConnectAsync<CombatShard>());
            Assert.That(current, Is.Not.SameAs(old));
            Assert.That(old.State.Ready, Is.False);
            Assert.That(opened, Is.EqualTo(2));
        }

        [Test]
        public void UnaryCommandsUseRenewedHeadersOnTheOriginalStream()
        {
            using var host = LiveHost.Start(50, "-test-argus", "-token-lifetime", "5s");
            var project = new WorldProject("example/combat", host.AuthUrl);
            int connections = 0;
            using var client = new WorldClient(WorldAuth.Argus(project, _ => { }), _ =>
            {
                connections++;
                return LiveClient.Channel(Carrier.Http2SubscribeAndSend, host.Address);
            }, GrpcSessionMode.ServerStreamAndUnary);
            Wait(client, client.SignInAsync());
            var shard = Wait(client, client.ConnectAsync<CombatShard>());
            var timer = Stopwatch.StartNew();
            Pump(client, () => timer.Elapsed >= TimeSpan.FromSeconds(6));
            var target = shard.State.Table<Health>().Entities[0];
            Assert.That(Wait(client, shard.Combat.Attack(target, 1)).Ok, Is.True);
            Assert.That(connections, Is.EqualTo(1));
        }

        [Test]
        public void CancelledBrowserHandoffDoesNotSaveAnAccount()
        {
            using var host = LiveHost.Start(50, "-test-argus");
            var project = new WorldProject("example/combat", host.AuthUrl);
            var store = new Store();
            using var ct = new CancellationTokenSource();
            using var client = new WorldClient(WorldAuth.Argus(project, _ => ct.Cancel(), store), host.Address);
            var attempt = client.SignInAsync(ct.Token);
            Assert.Catch<OperationCanceledException>(() => attempt.GetAwaiter().GetResult());
            Assert.That(client.Account, Is.Null);
            Assert.That(store.Login, Is.Null);
        }

        private sealed class Refusal : DelegatingHandler
        {
            public Refusal() : base(new HttpClientHandler()) { }
            protected override Task<HttpResponseMessage> SendAsync(HttpRequestMessage request, CancellationToken ct) =>
                Task.FromResult(new HttpResponseMessage(HttpStatusCode.Unauthorized) { Version = HttpVersion.Version20 });
        }

        [TestCase(false)]
        [TestCase(true)]
        public void AuthRefusalRenewsOnce(bool repeated)
        {
            using var host = LiveHost.Start(50, "-test-argus");
            var project = new WorldProject("example/combat", host.AuthUrl);
            int attempts = 0;
            using var client = new WorldClient(WorldAuth.Argus(project, _ => { }), _ =>
                ++attempts == 1 || repeated
                    ? GrpcChannel.ForAddress(host.Address, new GrpcChannelOptions { HttpHandler = new Refusal() })
                    : GrpcChannel.ForAddress(host.Address));

            Wait(client, client.SignInAsync());
            var task = client.ConnectAsync<CombatShard>();
            Pump(client, () => task.IsCompleted);
            Assert.That(attempts, Is.EqualTo(2));
            if (repeated)
            {
                Assert.Throws<UnauthorizedAccessException>(() => task.GetAwaiter().GetResult());
                Assert.That(client.Account, Is.Null);
            }
            else Assert.That(task.Result.State.Ready, Is.True);
        }

        [Test]
        public void CancelledConnectionNeverOpens()
        {
            using var client = new WorldClient(WorldAuth.DevPlayer("lee"), _ => throw new AssertionException("opened"));
            Wait(client, client.SignInAsync());
            using var ct = new CancellationTokenSource();
            var attempt = client.ConnectAsync<CombatShard>(ct.Token);
            ct.Cancel();
            Pump(client, () => attempt.IsCompleted);
            Assert.That(attempt.IsCanceled, Is.True);
        }
    }
}
