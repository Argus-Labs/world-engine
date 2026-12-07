using System;
using System.Collections.Generic;
using System.Linq;
using System.Threading.Tasks;
using NUnit.Framework;
using Shard.Combat;

namespace WorldEngine.Cardinal.Tests.Live
{
    /// <summary>
    /// One accepted session that streams from the shard while a live test does something to other
    /// callers, and must not notice.
    /// </summary>
    internal sealed class Bystander : IDisposable
    {
        private readonly List<Task<Result>> _commands = new List<Task<Result>>();

        public Bystander(LiveClient client)
        {
            Client = client;
            client.Session.FrameApplied += frame =>
            {
                Frames++;
                Skipped += frame.TicksSkipped;
            };
            client.Session.StatusChanged += status => Statuses.Add(status);
        }

        public LiveClient Client { get; }

        public int Frames { get; private set; }

        public ulong Skipped { get; private set; }

        public List<SessionStatus> Statuses { get; } = new List<SessionStatus>();

        /// <summary>Sends a command the game rejects: it changes nothing, and its reply is a round trip.</summary>
        public void Ask() => _commands.Add(Client.Shard.Combat.Attack(new Entity(999, 1), 1));

        public void Poll() => Client.Session.Poll();

        /// <summary>Requires that the session never left the stream it began on, and missed nothing.</summary>
        public void RequireUndisturbed(string who)
        {
            Client.PollUntil(() => _commands.All(command => command.IsCompleted), who + "'s commands");

            Assert.That(Statuses, Is.Empty, who + "'s session changed its status");
            Assert.That(Client.Session.Status, Is.EqualTo(SessionStatus.Live), who);
            Assert.That(Client.Session.LastStreamEnd, Is.EqualTo(StreamEnd.None), who);
            Assert.That(Skipped, Is.EqualTo(0ul), who + " missed ticks");
            Assert.That(Frames, Is.GreaterThan(0), who + " got no frame");
            Assert.That(_commands, Is.Not.Empty);
            foreach (Task<Result> command in _commands)
            {
                Assert.That(command.Result.Code, Is.EqualTo(ResultCode.Rejected), who + ": " + command.Result);
            }
        }

        public void Dispose() => Client.Dispose();
    }
}
