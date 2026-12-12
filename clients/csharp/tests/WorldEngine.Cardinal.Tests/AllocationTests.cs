using System;
using System.Collections.Generic;
using System.IO;
using System.Threading.Tasks;
using NUnit.Framework;
using Combat = Synthetic.Combat;
using Frame = WorldEngine.Proto.Cardinal.V2;

namespace WorldEngine.Cardinal.Tests
{
    /// <summary>
    /// Measures what applying a tick frame allocates, with <see cref="GC.GetAllocatedBytesForCurrentThread"/>.
    /// The frames are those of the corpus scenario synthetic-bench: 300 mobs, and frames that change
    /// 300 rows each. The same frame can be applied only once, so the test replays each with a
    /// tick of its own: it rewrites the frame's first field and leaves the rows as Go wrote them.
    /// </summary>
    /// <remarks>
    /// The numbers are those of CoreCLR's allocator. They show what the library asks the heap for
    /// and so carry over to Unity's Mono and IL2CPP, whose collectors are slower per byte; they do
    /// not show what IL2CPP itself adds, such as boxing in generic code it shares between types.
    /// </remarks>
    public class AllocationTests
    {
        private const int Rows = 300;
        private const int WarmUp = 200;
        private const int Measured = 1000;

        private static List<byte[]> _setup = new List<byte[]>();
        private static List<byte[]> _frames = new List<byte[]>();
        private ulong _tick;

        [OneTimeSetUp]
        public void LoadTheBenchScenario()
        {
            CorpusFile file = CorpusFile.Load(Path.Combine(CorpusFile.Directory, "synthetic-bench.golden"));
            _setup = new List<byte[]>();
            _frames = new List<byte[]>();

            foreach (CorpusStep step in file.Steps)
            {
                if (step.Verb != "recv")
                {
                    continue;
                }

                // ServerMessage.tick is field 3: one byte of tag.
                (step.Message[0] == 0x1a ? _frames : _setup).Add(step.Message);
            }

            Assert.That(_frames, Has.Count.EqualTo(6), "the tick frames of synthetic-bench");
        }

        [SetUp]
        public void StartTicksOver() => _tick = 5000;

        /// <summary>A session that has the baseline of the scenario and no handlers.</summary>
        private static ShardSession Live()
        {
            var session = new ShardSession(Combat.CombatSchema.Schema);
            session.Connect(new InMemoryTransport());
            foreach (byte[] message in _setup)
            {
                session.Receive(message);
            }

            Assert.That(session.Status, Is.EqualTo(SessionStatus.Live));
            Assert.That(session.State.Table<Combat.Position>().Count, Is.EqualTo(Rows));
            return session;
        }

        /// <summary>The same tick frame once per tick, for count ticks: frames alternate between the given ones.</summary>
        private byte[][] Replay(int count, params int[] which)
        {
            var frames = new byte[count][];
            for (int i = 0; i < count; i++)
            {
                frames[i] = Retick(_frames[which[i % which.Length]], ++_tick);
            }

            return frames;
        }

        /// <summary>Returns the ServerMessage with its tick frame's tick replaced.</summary>
        private static byte[] Retick(byte[] message, ulong tick)
        {
            var outer = new WireReader(message);
            Assert.That(outer.Next() && outer.Field == 3, Is.True);
            ReadOnlySpan<byte> frame = outer.ReadSpan();

            // Go writes fields in order, so the frame starts with its tick: one byte of tag and a varint.
            Assert.That(frame[0], Is.EqualTo(0x08));
            int rest = 1;
            while (frame[rest++] >= 0x80)
            {
            }

            var body = new WireWriter();
            body.AppendUInt64(1, tick);
            byte[] retick = new byte[body.Length + frame.Length - rest];
            body.Written.CopyTo(retick);
            frame.Slice(rest).CopyTo(retick.AsSpan(body.Length));

            var wrapped = new WireWriter();
            wrapped.AppendBytes(3, retick);
            return wrapped.Written.ToArray();
        }

        /// <summary>Applies frames to a session and returns the bytes allocated per frame.</summary>
        private double BytesPerFrame(ShardSession session, params int[] which)
        {
            foreach (byte[] frame in Replay(WarmUp, which))
            {
                session.Receive(frame);
            }

            byte[][] frames = Replay(Measured, which);
            long before = GC.GetAllocatedBytesForCurrentThread();
            for (int i = 0; i < frames.Length; i++)
            {
                session.Receive(frames[i]);
            }

            long allocated = GC.GetAllocatedBytesForCurrentThread() - before;
            Assert.That(session.Status, Is.EqualTo(SessionStatus.Live));
            Assert.That(session.State.Tick, Is.EqualTo(_tick));
            return (double)allocated / frames.Length;
        }

        private static void Report(string what, double bytes) =>
            TestContext.Progress.WriteLine("allocation: " + what + ": " + bytes.ToString("F1") + " B per frame of " + Rows + " changed rows");

        [Test]
        public void AFrameOfRowsOfNumbersAllocatesNothing()
        {
            double bytes = BytesPerFrame(Live(), 0, 1);

            Report("rows of numbers (Position), no handlers", bytes);
            Assert.That(bytes, Is.EqualTo(0));
        }

        [Test]
        public void HandlersAndWatchesAllocateNothing()
        {
            ShardSession session = Live();
            Table<Combat.Position> positions = session.State.Table<Combat.Position>();
            double sum = 0;
            int frames = 0;

            positions.Updated += (Entity entity, in Combat.Position previous, in Combat.Position current) => sum += current.X - previous.X;
            positions.AnyChange += (table, entity, change) => sum += 1;
            session.FrameApplied += frame => frames++;
            foreach (Entity entity in positions.Entities.ToArray())
            {
                session.State.Watch<Combat.Position>(entity, position => sum += position.Y);
            }

            double bytes = BytesPerFrame(session, 0, 1);

            Report("rows of numbers, a table handler, an observer and 300 watches", bytes);
            Assert.That(frames, Is.EqualTo(WarmUp + Measured));
            Assert.That(sum, Is.Not.EqualTo(0));
            Assert.That(bytes, Is.EqualTo(0));
        }

        // A string in a row is a new string every time the row changes: the only allocation there is.
        [Test]
        public void AFrameOfRowsWithAStringAllocatesTheStrings()
        {
            double bytes = BytesPerFrame(Live(), 2);

            // "mob-000" is 7 characters: on CoreCLR 22 bytes of header and terminator plus 14 of text,
            // rounded up to 40. One string per row and nothing else, whatever a string costs here.
            Report("rows with one 7-character string each (EnemyTag), no handlers", bytes);
            Assert.That(bytes, Is.InRange(Rows * 30.0, Rows * 56.0));
        }

        // Rows that come and go: the table keeps its room.
        [Test]
        public void AddingAndRemovingRowsAllocatesNothing()
        {
            ShardSession session = Live();
            Table<Combat.Velocity> velocities = session.State.Table<Combat.Velocity>();
            int added = 0, removed = 0;
            velocities.Added += (Entity entity, in Combat.Velocity row) => added++;
            velocities.Removed += (Entity entity, in Combat.Velocity row) => removed++;

            double bytes = BytesPerFrame(session, 3, 4);

            Report("300 rows removed or 300 rows added (Velocity), with handlers", bytes);
            Assert.That(added, Is.EqualTo((WarmUp + Measured) / 2 * Rows));
            Assert.That(removed, Is.EqualTo((WarmUp + Measured) / 2 * Rows));
            Assert.That(velocities.Count, Is.EqualTo(Rows));
            Assert.That(bytes, Is.EqualTo(0));
        }

        // An event is a struct handed to its handlers and gone.
        [Test]
        public void EventsOfNumbersAllocateNothing()
        {
            ShardSession session = Live();
            double sum = 0;
            int events = 0;
            new Combat.CombatShard(session).Combat.EnemyDeath += death =>
            {
                sum += death.Pos.X;
                events++;
            };

            double bytes = BytesPerFrame(session, 5);

            Report("300 events of numbers (EnemyDeath), one handler", bytes);
            Assert.That(events, Is.EqualTo((WarmUp + Measured) * Rows));
            Assert.That(sum, Is.Not.EqualTo(0));
            Assert.That(bytes, Is.EqualTo(0));
        }

        // What the same frames cost when stock protoc code decodes them: the classes protoc
        // generates for the frame and for the row, every row decoded and nothing kept.
        [Test]
        public void StockProtobufClassesAllocatePerFrameAndPerRow()
        {
            byte[][] frames = Replay(WarmUp + Measured, 0, 1);
            double sum = 0;

            long before = 0;
            for (int i = 0; i < frames.Length; i++)
            {
                if (i == WarmUp)
                {
                    before = GC.GetAllocatedBytesForCurrentThread();
                }

                // The span overloads are the cheapest way in: no stream object per message.
                Frame.ServerMessage message = Frame.ServerMessage.Parser.ParseFrom(new ReadOnlySpan<byte>(frames[i]));
                foreach (Frame.TableUpserts upserts in message.Tick.Upserts)
                {
                    for (int row = 0; row < upserts.Rows.Count; row++)
                    {
                        sum += Protoc.Position.Parser.ParseFrom(upserts.Rows[row].Span).X;
                    }
                }
            }

            double bytes = (double)(GC.GetAllocatedBytesForCurrentThread() - before) / Measured;

            Report("the same frames decoded by stock protoc classes (Google.Protobuf 3.31.1)", bytes);
            Assert.That(sum, Is.Not.EqualTo(0));
            Assert.That(bytes, Is.GreaterThan(Rows * 40.0));
        }

        /// <summary>A tick frame that carries nothing but the reply "OK" to one command.</summary>
        private byte[] ReplyTo(ulong seq)
        {
            var reply = new WireWriter();
            reply.AppendUInt64(1, seq);
            reply.AppendUInt32(2, 1);

            var frame = new WireWriter();
            frame.AppendUInt64(1, ++_tick);
            frame.AppendBytes(6, reply.Written);

            var message = new WireWriter();
            message.AppendBytes(3, frame.Written);
            return message.Written.ToArray();
        }

        // A command costs its task: the price of an awaitable call. The message the session keeps,
        // to send again should the stream break, is in a buffer it uses again once the command has
        // its reply, so a game that sends and is answered pays for the buffer once.
        [Test]
        public void ACommandAllocatesItsTask()
        {
            ShardSession session = Live();
            var command = new Combat.AttackPlayerCommand("Ann", 5);

            var replies = new byte[WarmUp + Measured][];
            for (int i = 0; i < replies.Length; i++)
            {
                replies[i] = ReplyTo((ulong)i + 1);
            }

            Task<Result> last = Task.FromResult(default(Result));
            for (int i = 0; i < WarmUp; i++)
            {
                last = session.Send(Combat.CombatSchema.AttackPlayerCommand, command);
                session.Receive(replies[i]);
            }

            long before = GC.GetAllocatedBytesForCurrentThread();
            for (int i = WarmUp; i < replies.Length; i++)
            {
                last = session.Send(Combat.CombatSchema.AttackPlayerCommand, command);
                session.Receive(replies[i]);
            }

            double bytes = (double)(GC.GetAllocatedBytesForCurrentThread() - before) / Measured;

            TestContext.Progress.WriteLine(
                "allocation: one command sent and answered (task, pending entry, the bytes the in-memory transport keeps): "
                + bytes.ToString("F1") + " B");
            Assert.That(last.IsCompleted && last.Result.Ok, Is.True);
            Assert.That(session.PendingCommands, Is.EqualTo(0));
            Assert.That(bytes, Is.LessThan(400));
        }

        // A command that goes out while others still wait cannot use their buffers: it pays for
        // one of its own, which later commands then use. The window bounds how many there can be.
        [Test]
        public void ACommandSentWhileOthersWaitAllocatesItsBufferToo()
        {
            ShardSession session = Live();
            var command = new Combat.AttackPlayerCommand("Ann", 5);

            // Warm the code up on a command that is answered, which leaves one buffer behind.
            for (int i = 0; i < WarmUp; i++)
            {
                session.Send(Combat.CombatSchema.AttackPlayerCommand, command);
                session.Receive(ReplyTo((ulong)i + 1));
            }

            const int waiting = ShardSession.Window - 1;
            Task<Result> last = Task.FromResult(default(Result));
            long before = GC.GetAllocatedBytesForCurrentThread();
            for (int i = 0; i < waiting; i++)
            {
                last = session.Send(Combat.CombatSchema.AttackPlayerCommand, command);
            }

            double bytes = (double)(GC.GetAllocatedBytesForCurrentThread() - before) / waiting;

            TestContext.Progress.WriteLine(
                "allocation: one command sent while " + waiting + " wait (the above and a buffer for its message): "
                + bytes.ToString("F1") + " B");
            Assert.That(last.IsCompleted, Is.False);
            Assert.That(session.PendingCommands, Is.EqualTo(waiting));
            Assert.That(bytes, Is.LessThan(600));
        }
    }
}
