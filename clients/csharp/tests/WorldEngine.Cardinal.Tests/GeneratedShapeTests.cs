using System;
using System.Collections.Generic;
using System.Linq;
using System.Reflection;
using System.Threading;
using System.Threading.Tasks;
using NUnit.Framework;
using Shard.Combat;
using Frame = WorldEngine.Proto.Cardinal.V2;

namespace WorldEngine.Cardinal.Tests
{
    /// <summary>
    /// Holds the code `world gen` writes for the ShatterMark shard to the shape of the API sketch's
    /// Combat.g.cs: the same namespace, the same members with the same signatures, and the sketch's
    /// usage, which must compile as it stands. Most of this file is a test by compiling.
    /// </summary>
    /// <remarks>
    /// Where the generated code differs from the sketch, and why:
    /// <list type="bullet">
    /// <item>Entity is <see cref="WorldEngine.Cardinal.Entity"/> of the runtime, not a type each
    /// generated file declares: the state mirror is keyed by it, and a client of two shards must
    /// not get two entity types. It is the same readonly struct with the same ulong Value.</item>
    /// <item>Health, ShatterMark and DamageDealt are readonly structs with a positional constructor
    /// and get-only properties, not sealed records. A record is a class: one heap object per
    /// decoded row, which is the allocation the client exists to avoid, and records need C# 9
    /// compiler support that netstandard2.1 lacks without a shim. So there is no `with`, and
    /// equality and ToString are the ones every struct has.</item>
    /// <item>The commands have body types of their own, Attack and CastShatter, which the sketch
    /// leaves out. The methods of CombatApi take the fields as parameters, as in the sketch.</item>
    /// <item>The DamageDealt event has add and remove accessors, because the session holds the
    /// handlers; `+=` and `-=` work as on any event.</item>
    /// <item>The file also declares CombatShard (the `shard` of the sketch's usage), CombatSchema
    /// (epoch, hash and type IDs) and the internal CombatWire (readers and writers).</item>
    /// </list>
    /// </remarks>
    public class GeneratedShapeTests
    {
        private static readonly Entity Enemy = new Entity(7, 1);

        // The members of the sketch's CombatApi, by signature: each line fails to compile if the
        // generated member has another name, parameter list or type.
        [Test]
        public void CombatApiHasTheMembersOfTheSketch()
        {
            var shard = new CombatShard();
            CombatApi api = shard.Combat;

            Func<Entity, Task<Result>> castShatter = api.CastShatter;
            Func<Entity, int, Task<Result>> attack = api.Attack;
            Action<DamageDealt> handler = d => { };
            api.DamageDealt += handler;
            api.DamageDealt -= handler;

            Assert.That(castShatter, Is.Not.Null);
            Assert.That(attack, Is.Not.Null);

            // And nothing else: a method per command and an event per event.
            const BindingFlags declared = BindingFlags.Public | BindingFlags.Instance | BindingFlags.DeclaredOnly;
            Assert.That(typeof(CombatApi).Namespace, Is.EqualTo("Shard.Combat"));
            Assert.That(typeof(CombatApi).IsSealed, Is.True);
            Assert.That(
                typeof(CombatApi).GetMethods(declared).Where(m => !m.IsSpecialName).Select(m => m.Name).OrderBy(n => n, StringComparer.Ordinal),
                Is.EqualTo(new[] { "Attack", "CastShatter" }));
            Assert.That(typeof(CombatApi).GetEvents(declared).Select(e => e.Name + ": " + e.EventHandlerType), Is.EqualTo(new[]
            {
                "DamageDealt: " + typeof(Action<DamageDealt>),
            }));
            Assert.That(typeof(CombatApi).GetProperties(declared), Is.Empty);
            Assert.That(typeof(CombatApi).GetFields(declared), Is.Empty);
        }

        // The sketch's types, built and read the way a positional record is.
        [Test]
        public void TheTypesHaveTheMembersOfTheSketch()
        {
            var health = new Health(90, 100);
            int current = health.Current, max = health.Max;

            var mark = new ShatterMark(200, 160ul);
            int percent = mark.Percent;
            ulong expiresAt = mark.ExpiresAt;

            var dealt = new DamageDealt(Enemy, 20, true);
            Entity target = dealt.Target;
            int amount = dealt.Amount;
            bool shattered = dealt.Shattered;

            Assert.That((current, max, percent, expiresAt, target, amount, shattered), Is.EqualTo((90, 100, 200, 160ul, Enemy, 20, true)));
            Assert.That(default(Entity).Value, Is.EqualTo(0ul), "all 64 bits, always");
            Assert.That(typeof(Entity).GetField(nameof(Entity.Value))!.FieldType, Is.EqualTo(typeof(ulong)));

            foreach (Type type in new[] { typeof(Health), typeof(ShatterMark), typeof(DamageDealt) })
            {
                Assert.That(type.Namespace, Is.EqualTo("Shard.Combat"));
                Assert.That(type.IsValueType, Is.True, type.Name + " is a struct, where the sketch has a record");
                Assert.That(type.GetProperties().All(p => !p.CanWrite), Is.True, type.Name + " cannot be changed");
            }
        }

        // The usage from the sketch, word for word but for the names of what it calls into.
        [Test]
        public void TheUsageOfTheSketchCompilesAndDoesWhatItSays()
        {
            SynchronizationContext.SetSynchronizationContext(null);

            var fake = new FakeShard();
            fake.GoLive(10, (Enemy, 100, 100));
            CombatShard shard = fake.Client;
            Entity enemy = Enemy;
            var toasts = new List<string>();
            var bar = new HealthBar();
            var popped = new List<(Entity, int, bool)>();

            void ShowToast(string text) => toasts.Add(text);
            void PopNumber(Entity target, int amount, bool shattered) => popped.Add((target, amount, shattered));

            async Task Usage()
            {
                var r = await shard.Combat.Attack(enemy, 10);
                if (!r.Ok) ShowToast(r.Error);                       // "no such target"
                shard.State.Watch<Health>(enemy, hp => bar.Set(hp.Current, hp.Max));  // state diffs, not events
                shard.Combat.DamageDealt += d => PopNumber(d.Target, d.Amount, d.Shattered);
            }

            Task usage = Usage();

            var rejected = new Frame.TickFrame { Tick = 11 };
            rejected.Replies.Add(FakeShard.Reply(1, Frame.ReplyCode.Rejected, "no such target"));
            fake.Tick(rejected);

            Assert.That(usage.IsCompletedSuccessfully, Is.True);
            Assert.That(toasts, Is.EqualTo(new[] { "no such target" }));
            Assert.That(bar.Shown, Is.EqualTo((100, 100)));

            var hit = new Frame.TickFrame { Tick = 12 };
            hit.Upserts.Add(FakeShard.Health((enemy, 80, 100)));
            hit.Events.Add(FakeShard.Damage(enemy, 20, shattered: true));
            fake.Tick(hit);

            Assert.That(bar.Shown, Is.EqualTo((80, 100)));
            Assert.That(popped, Is.EqualTo(new[] { (enemy, 20, true) }));
        }

        private sealed class HealthBar
        {
            public (int, int) Shown { get; private set; }

            public void Set(int current, int max) => Shown = (current, max);
        }
    }
}
