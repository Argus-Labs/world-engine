using System;
using System.Collections.Generic;
using NUnit.Framework;

namespace WorldEngine.Cardinal.Tests
{
    public class EntityTests
    {
        [Test]
        public void BothWordsAlwaysTravel()
        {
            var entity = new Entity(index: 0x8000_0001u, generation: 7);

            Assert.That(entity.Value, Is.EqualTo(0x8000_0001_0000_0007ul));
            Assert.That(entity.Index, Is.EqualTo(0x8000_0001u));
            Assert.That(entity.Generation, Is.EqualTo(7u));
            Assert.That(entity.IsNone, Is.False);
            Assert.That(Entity.None.IsNone, Is.True);
        }

        [Test]
        public void TheJsonFormIsADecimalString()
        {
            var entity = new Entity(ulong.MaxValue);

            Assert.That(entity.ToString(), Is.EqualTo("18446744073709551615"));
            Assert.That(Entity.Parse("18446744073709551615"), Is.EqualTo(entity));
            Assert.That(Entity.TryParse("-1", out _), Is.False);
            Assert.That(Entity.TryParse("1.5", out _), Is.False);

            var json = new JsonWriter();
            json.Value(entity);
            Assert.That(json.ToString(), Is.EqualTo("\"18446744073709551615\""));
        }

        // An entity never turns into a narrower integer by itself: the only way to a number is Value,
        // which is 64 bits wide.
        [Test]
        public void NothingNarrowsAnEntity()
        {
            foreach (var method in typeof(Entity).GetMethods())
            {
                Assert.That(method.Name, Is.Not.EqualTo("op_Implicit").And.Not.EqualTo("op_Explicit"));
            }

            Assert.That(typeof(Entity).GetField(nameof(Entity.Value))!.FieldType, Is.EqualTo(typeof(ulong)));
        }

        [Test]
        public void EntitiesThatDifferInOneWordAreDifferentKeys()
        {
            var seen = new Dictionary<Entity, int>(EntityComparer.Instance);
            for (uint index = 0; index < 64; index++)
            {
                for (uint generation = 1; generation <= 64; generation++)
                {
                    seen.Add(new Entity(index, generation), 0);
                }
            }

            Assert.That(seen, Has.Count.EqualTo(64 * 64));
            Assert.That(new Entity(1, 2), Is.Not.EqualTo(new Entity(2, 1)));
            Assert.That(new Entity(1, 2).CompareTo(new Entity(2, 1)), Is.LessThan(0));
        }

        [Test]
        public void StringsOrderByCodePoint()
        {
            // U+FF5E sorts before U+1F600 by code point, and after it by UTF-16 code unit.
            var map = CardinalMap.From(new[]
            {
                new KeyValuePair<string, int>("\U0001F600", 2),
                new KeyValuePair<string, int>("～", 1),
                new KeyValuePair<string, int>("a", 0),
            });

            Assert.That(map.Keys.ToArray(), Is.EqualTo(new[] { "a", "～", "\U0001F600" }));
            Assert.That(map["\U0001F600"], Is.EqualTo(2));
            Assert.That(map.ContainsKey("b"), Is.False);
            Assert.That(string.CompareOrdinal("～", "\U0001F600"), Is.GreaterThan(0));
        }
    }
}
