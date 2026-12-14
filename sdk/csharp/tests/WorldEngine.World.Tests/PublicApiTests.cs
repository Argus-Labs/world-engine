using System;
using System.Collections.Generic;
using NUnit.Framework;
using Shard.Combat;
using WorldEngine.World.Grpc;

namespace WorldEngine.World.Tests
{
    public class PublicApiTests
    {
        [Test]
        public void EachConnectionGetsItsOwnPlayerHeaders()
        {
            var dev = SessionHeaders.DevPlayer("lee");
            var signedIn = SessionHeaders.Bearer("first");
            var refreshed = SessionHeaders.Bearer("second");
            Assert.That(dev.Count, Is.EqualTo(1));
            Assert.That(dev[0].Key, Is.EqualTo("x-player-id"));
            Assert.That(dev[0].Value, Is.EqualTo("lee"));
            Assert.That(signedIn.Count, Is.EqualTo(1));
            Assert.That(signedIn[0].Key, Is.EqualTo("authorization"));
            Assert.That(signedIn[0].Value, Is.EqualTo("Bearer first"));
            Assert.That(refreshed[0].Value, Is.EqualTo("Bearer second"));
        }

        [Test]
        public void SchemaAndMirrorExposeReadOnlyCollections()
        {
            var schema = CombatSchema.Schema;
            using var session = new ShardSession(schema);
            var types = (IList<SchemaType>)schema.Types;
            var tables = (IList<Table>)session.State.Tables;
            var singletons = (IList<Singleton>)session.State.Singletons;
            Assert.Throws<NotSupportedException>(() => types.Clear());
            Assert.Throws<NotSupportedException>(() => tables.Clear());
            Assert.Throws<NotSupportedException>(() => singletons.Clear());
            Assert.That(session.State.Table<Health>().Type, Is.SameAs(CombatSchema.Health));
        }

        [Test]
        public void SchemaRejectsAmbiguousStateLookups()
        {
            var health = CombatSchema.Health;
            var duplicate = new TableType<Health>(health.Id + 1, "other.Health", health.Read, health.Json);
            Assert.Throws<ArgumentException>(() => new Schema(1, default, health, duplicate));
            Assert.Throws<ArgumentException>(() => new Schema(1, default, health, null!));
        }

        [Test]
        public void InvalidDescriptorsDoNotSpendASequenceNumber()
        {
            var shard = new FakeShard();
            shard.GoLive(10);
            var session = shard.Session;
            var attack = CombatSchema.Attack;
            var other = new CommandType<Attack>(attack.Id, "other.Attack", attack.Read, attack.Write, attack.Json);
            var damage = CombatSchema.DamageDealt;
            var foreign = new EventType<DamageDealt>(damage.Id, "other.DamageDealt", damage.Read, damage.Json);
            Assert.Throws<ArgumentException>(() => { _ = session.Send(other, new Attack(default, 1)); });
            Assert.Throws<ArgumentException>(() => { _ = session.SendEncoded(damage.Id, default); });
            Assert.Throws<ArgumentException>(() => session.Events(foreign));
            Assert.That(session.PendingCommands, Is.Zero);
            _ = session.SendEncoded(attack.Id, default);
            _ = session.Send(attack, new Attack(default, 1));
            Assert.That(shard.CommandSeqs(), Is.EqualTo(new ulong[] { 1, 2 }));
        }
    }
}
