using System;
using System.Collections.Generic;
using System.Globalization;
using System.IO;
using System.Text;
using System.Threading.Tasks;
using Combat = Synthetic.Combat;

namespace WorldEngine.Cardinal.Bench
{
    /// <summary>
    /// What a piece of work allocated, as far as the runtime it ran on can tell. A number the
    /// runtime cannot tell is -1.
    /// </summary>
    public readonly struct Allocation
    {
        public Allocation(long bytes, long count, long heapGrowth)
        {
            Bytes = bytes;
            Count = count;
            HeapGrowth = heapGrowth;
        }

        /// <summary>The bytes of the managed objects made.</summary>
        public long Bytes { get; }

        /// <summary>How many managed objects were made.</summary>
        public long Count { get; }

        /// <summary>
        /// By how much the managed heap in use grew, for a runtime whose collector the caller has
        /// turned off. It counts whole blocks of the heap, so it tells of what was allocated only
        /// over many rounds.
        /// </summary>
        public long HeapGrowth { get; }
    }

    /// <summary>Reads what the calling thread allocates between two calls. Neither call may allocate.</summary>
    public interface IAllocationMeter
    {
        void Begin();

        Allocation End();
    }

    /// <summary>One line of the bench: what one unit of a piece of work allocated, over many.</summary>
    public sealed class BenchResult
    {
        public BenchResult(string name, string unit, long units, Allocation allocated)
        {
            Name = name;
            Unit = unit;
            Units = units;
            Allocated = allocated;
        }

        public string Name { get; }

        /// <summary>What the numbers are per: a frame, a command, a message.</summary>
        public string Unit { get; }

        /// <summary>How many units were measured.</summary>
        public long Units { get; }

        /// <summary>What all the units allocated together.</summary>
        public Allocation Allocated { get; }

        public double BytesPerUnit => Per(Allocated.Bytes);

        public double CountPerUnit => Per(Allocated.Count);

        public double HeapGrowthPerUnit => Per(Allocated.HeapGrowth);

        private double Per(long total) => total < 0 ? -1 : (double)total / Units;

        /// <summary>The line, with the numbers the runtime could tell and no word of the others.</summary>
        public override string ToString()
        {
            var text = new StringBuilder(Name).Append(':');
            int start = text.Length;
            Show(text, start, BytesPerUnit, "B");
            Show(text, start, CountPerUnit, "allocations");
            Show(text, start, HeapGrowthPerUnit, "B of heap growth");
            return text.Append(" per ").Append(Unit).Append(" (").Append(Units.ToString(CultureInfo.InvariantCulture)).Append(" measured)").ToString();
        }

        private static void Show(StringBuilder text, int start, double value, string what)
        {
            if (value < 0)
            {
                return;
            }

            text.Append(text.Length > start ? ", " : " ").Append(value.ToString("F1", CultureInfo.InvariantCulture)).Append(' ').Append(what);
        }
    }

    /// <summary>
    /// Applies recorded frames to a session and reports what each allocates: the frames of the
    /// corpus scenario synthetic-bench, 300 mobs and frames that change 300 rows each, and the
    /// scenario synthetic as it was recorded. It is one file with no dependency but the runtime and
    /// the generated Synthetic client, so that the .NET tests and a Unity player run the very same
    /// cases and differ only in the meter: tests/WorldEngine.Cardinal.Tests compiles this file too.
    /// </summary>
    /// <remarks>
    /// The same frame can be applied only once, so each is replayed with a tick of its own: the
    /// bench rewrites the frame's first field and leaves the rows as Go wrote them. The cases are
    /// those of AllocationTests, which says of each what it must cost.
    /// </remarks>
    public sealed class FrameBench
    {
        public const int Rows = 300;
        public const int WarmUp = 200;
        public const int Measured = 1000;

        /// <summary>How many times the scenario synthetic is played after its first play.</summary>
        public const int Plays = 100;

        private readonly IAllocationMeter _meter;
        private readonly List<byte[]> _setup = new List<byte[]>();
        private readonly List<byte[]> _frames = new List<byte[]>();
        private readonly List<Step> _scenario;
        private ulong _tick = 5000;
        private object? _kept;
        private long _spun;

        public FrameBench(string corpusDirectory, IAllocationMeter meter)
        {
            _meter = meter ?? throw new ArgumentNullException(nameof(meter));

            foreach (Step step in Load(Path.Combine(corpusDirectory, "synthetic-bench.golden")))
            {
                if (step.Verb == "recv")
                {
                    // ServerMessage.tick is field 3: one byte of tag.
                    (step.Message[0] == 0x1a ? _frames : _setup).Add(step.Message);
                }
            }

            Require(_frames.Count == 6, "synthetic-bench.golden has " + _frames.Count + " tick frames, not 6");
            _scenario = Load(Path.Combine(corpusDirectory, "synthetic.golden"));
        }

        /// <summary>The object the last control round made: it is kept, as a row would be.</summary>
        public object? Kept => _kept;

        /// <summary>Runs every case, each on a session of its own, and returns one line per case.</summary>
        public List<BenchResult> Run()
        {
            var results = new List<BenchResult>();

            // What the meter itself reads: of nothing, and of work whose cost is known.
            results.Add(Control("control: a round that allocates nothing", 0));
            results.Add(Control("control: a round that makes one byte[24]", 1));
            results.Add(Control("control: a round that makes one object", 2));

            Scenario(results);

            results.Add(Numbers());
            results.Add(Handlers());
            results.Add(Strings());
            results.Add(AddingAndRemoving());
            results.Add(Events());
            results.Add(Command());

            return results;
        }

        private static void Require(bool holds, string otherwise)
        {
            if (!holds)
            {
                throw new InvalidOperationException("bench: " + otherwise);
            }
        }

        private BenchResult Control(string name, int kind)
        {
            for (int i = 0; i < WarmUp; i++)
            {
                Round(kind);
            }

            _meter.Begin();
            for (int i = 0; i < Measured; i++)
            {
                Round(kind);
            }

            Allocation allocated = _meter.End();
            return new BenchResult(name, "round", Measured, allocated);
        }

        private void Round(int kind)
        {
            switch (kind)
            {
                case 1:
                    _kept = new byte[24];
                    break;
                case 2:
                    _kept = new object();
                    break;
                default:
                    _spun++;
                    break;
            }
        }

        /// <summary>A session that has the baseline of synthetic-bench and no handlers.</summary>
        private ShardSession Live()
        {
            var session = new ShardSession(Combat.CombatSchema.Schema);
            session.Connect(new InMemoryTransport());
            foreach (byte[] message in _setup)
            {
                session.Receive(message);
            }

            Require(session.Status == SessionStatus.Live, "the session is " + session.Status + " after the baseline: " + session.FaultReason);
            Require(session.State.Table<Combat.Position>().Count == Rows, "the baseline has " + session.State.Table<Combat.Position>().Count + " positions");
            return session;
        }

        /// <summary>The same tick frame once per tick, for count ticks: frames alternate between the given ones.</summary>
        private byte[][] Replay(int count, int[] which)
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
            Require(outer.Next() && outer.Field == 3, "not a tick frame");
            ReadOnlySpan<byte> frame = outer.ReadSpan();

            // Go writes fields in order, so the frame starts with its tick: one byte of tag and a varint.
            Require(frame[0] == 0x08, "the tick frame does not start with its tick");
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

        /// <summary>Applies frames to a session and returns what the measured ones allocated.</summary>
        private BenchResult Frames(string name, ShardSession session, params int[] which)
        {
            foreach (byte[] frame in Replay(WarmUp, which))
            {
                session.Receive(frame);
            }

            byte[][] frames = Replay(Measured, which);
            _meter.Begin();
            for (int i = 0; i < frames.Length; i++)
            {
                session.Receive(frames[i]);
            }

            Allocation allocated = _meter.End();
            Require(session.Status == SessionStatus.Live, name + ": the session is " + session.Status + ": " + session.FaultReason);
            Require(session.State.Tick == _tick, name + ": the state is of tick " + session.State.Tick + ", not " + _tick);
            return new BenchResult(name, "frame of " + Rows + " changed rows", Measured, allocated);
        }

        private BenchResult Numbers() => Frames("rows of numbers (Position), no handlers", Live(), 0, 1);

        private BenchResult Handlers()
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

            BenchResult result = Frames("rows of numbers, a table handler, an observer and " + Rows + " watches", session, 0, 1);
            Require(frames == WarmUp + Measured, "the frame handler ran " + frames + " times");
            Require(sum != 0, "the row handlers saw nothing");
            return result;
        }

        // A string in a row is a new string every time the row changes: the only allocation there is.
        private BenchResult Strings() => Frames("rows with one 7-character string each (EnemyTag), no handlers", Live(), 2);

        // Rows that come and go: the table keeps its room.
        private BenchResult AddingAndRemoving()
        {
            ShardSession session = Live();
            Table<Combat.Velocity> velocities = session.State.Table<Combat.Velocity>();
            int added = 0, removed = 0;
            velocities.Added += (Entity entity, in Combat.Velocity row) => added++;
            velocities.Removed += (Entity entity, in Combat.Velocity row) => removed++;

            BenchResult result = Frames(Rows + " rows removed or " + Rows + " rows added (Velocity), with handlers", session, 3, 4);
            Require(added == (WarmUp + Measured) / 2 * Rows, "the added handler ran " + added + " times");
            Require(removed == (WarmUp + Measured) / 2 * Rows, "the removed handler ran " + removed + " times");
            Require(velocities.Count == Rows, "the table has " + velocities.Count + " velocities");
            return result;
        }

        // An event is a struct handed to its handlers and gone.
        private BenchResult Events()
        {
            ShardSession session = Live();
            double sum = 0;
            int events = 0;
            new Combat.CombatShard(session).Combat.EnemyDeath += death =>
            {
                sum += death.Pos.X;
                events++;
            };

            BenchResult result = Frames(Rows + " events of numbers (EnemyDeath), one handler", session, 5);
            Require(events == (WarmUp + Measured) * Rows, "the event handler ran " + events + " times");
            Require(sum != 0, "the event handler saw nothing");
            return new BenchResult(result.Name, "frame of " + Rows + " events", result.Units, result.Allocated);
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

        // A command costs its task. The message the session keeps, to send again should the stream
        // break, is in a buffer it uses again once the command has its reply.
        private BenchResult Command()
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

            _meter.Begin();
            for (int i = WarmUp; i < replies.Length; i++)
            {
                last = session.Send(Combat.CombatSchema.AttackPlayerCommand, command);
                session.Receive(replies[i]);
            }

            Allocation allocated = _meter.End();
            Require(last.IsCompleted && last.Result.Ok, "the last command has no reply");
            Require(session.PendingCommands == 0, session.PendingCommands + " commands still wait");
            return new BenchResult(
                "one command sent and answered (its task, its pending entry, the bytes the in-memory transport keeps)",
                "command", Measured, allocated);
        }

        /// <summary>
        /// Plays the scenario synthetic as the corpus recorded it: a hello, a baseline in two parts
        /// and tick frames, to a session nobody listens to. The first play is checked step by step
        /// against the state the corpus expects, and reported by itself: it pays for what a
        /// process makes once. Then come <see cref="Plays"/> plays, each on a new session.
        /// </summary>
        private void Scenario(List<BenchResult> results)
        {
            int messages = 0;
            foreach (Step step in _scenario)
            {
                if (step.Verb == "recv")
                {
                    messages++;
                }
            }

            var first = new Tally();
            Play(first, true);
            results.Add(new BenchResult(
                "the scenario synthetic, played for the first time in the process, checked against the corpus",
                "message", messages, first.All()));

            var later = new Tally();
            for (int i = 0; i < Plays; i++)
            {
                Play(later, false);
            }

            results.Add(new BenchResult("the scenario synthetic on a new session: its hello", "message", later.Hellos, later.Hello()));
            results.Add(new BenchResult("the scenario synthetic on a new session: a part of its baseline", "message", later.Parts, later.Baseline()));
            results.Add(new BenchResult("the scenario synthetic on a new session: a tick frame", "message", later.Ticks, later.Tick()));
        }

        private void Play(Tally tally, bool check)
        {
            var session = new ShardSession(Combat.CombatSchema.Schema);
            var json = new JsonWriter();

            foreach (Step step in _scenario)
            {
                string at = "synthetic.golden:" + step.Line + " (" + step.Verb + ")";
                switch (step.Verb)
                {
                    case "connect":
                        session.Connect(new InMemoryTransport());
                        break;
                    case "recv":
                        _meter.Begin();
                        session.Receive(step.Message);
                        tally.Add(step.Message[0], _meter.End());
                        break;
                    case "command":
                        ReadCommand(step.Message, out uint typeId, out byte[] payload);
                        session.Resend(typeId, payload);
                        break;
                    default:
                        throw new InvalidOperationException("bench: " + at + ": not a step the bench plays");
                }

                if (!check || step.Want == null)
                {
                    continue;
                }

                json.Reset();
                session.State.WriteJson(json);
                string holds = json.ToString();
                Require(holds == StateOf(step.Want), at + ": the session holds\n" + holds + "\nand the corpus expects\n" + StateOf(step.Want));
                tally.Checked++;
            }

            Require(session.Status == SessionStatus.Live, "the scenario synthetic leaves the session " + session.Status + ": " + session.FaultReason);
            Require(!check || tally.Checked > 0, "the scenario synthetic has no state to check");
        }

        /// <summary>Takes apart the ClientMessage of a "command" step.</summary>
        private static void ReadCommand(byte[] clientMessage, out uint typeId, out byte[] payload)
        {
            typeId = 0;
            payload = Array.Empty<byte>();

            var message = new WireReader(clientMessage);
            while (message.Next())
            {
                Require(message.Field == 2, "not a command");

                WireReader command = message.ReadMessage();
                while (command.Next())
                {
                    switch (command.Field)
                    {
                        case 1:
                            command.ReadUInt64();
                            break;
                        case 2:
                            typeId = command.ReadUInt32();
                            break;
                        default:
                            payload = command.ReadSpan().ToArray();
                            break;
                    }
                }
            }
        }

        /// <summary>Returns the "state" member of what the corpus expects: the last one, and the only one outside a string.</summary>
        private static string StateOf(string want)
        {
            const string member = ",\"state\":";
            int at = want.IndexOf(member, StringComparison.Ordinal);
            Require(at > 0, "an expected line of the corpus has no state");
            return want.Substring(at + member.Length, want.Length - at - member.Length - 1);
        }

        /// <summary>What the messages of the scenario allocated, by the kind of message.</summary>
        private sealed class Tally
        {
            private readonly long[] _bytes = new long[3];
            private readonly long[] _count = new long[3];
            private readonly long[] _heap = new long[3];
            private readonly long[] _messages = new long[3];

            public int Checked;

            public long Hellos => _messages[0];

            public long Parts => _messages[1];

            public long Ticks => _messages[2];

            /// <summary>Adds one message, known by its first byte: the tag of the ServerMessage's one field.</summary>
            public void Add(byte tag, Allocation allocated)
            {
                int kind = tag == 0x0a ? 0 : tag == 0x12 ? 1 : 2;
                _messages[kind]++;
                _bytes[kind] = Sum(_bytes[kind], allocated.Bytes);
                _count[kind] = Sum(_count[kind], allocated.Count);
                _heap[kind] = Sum(_heap[kind], allocated.HeapGrowth);
            }

            private static long Sum(long total, long more) => total < 0 || more < 0 ? -1 : total + more;

            private Allocation Of(int kind) => new Allocation(_bytes[kind], _count[kind], _heap[kind]);

            public Allocation Hello() => Of(0);

            public Allocation Baseline() => Of(1);

            public Allocation Tick() => Of(2);

            public Allocation All() => new Allocation(
                Sum(Sum(_bytes[0], _bytes[1]), _bytes[2]),
                Sum(Sum(_count[0], _count[1]), _count[2]),
                Sum(Sum(_heap[0], _heap[1]), _heap[2]));
        }

        /// <summary>One step of a scenario of the golden corpus. clients/golden/doc.go describes the format.</summary>
        private sealed class Step
        {
            public string Verb = "";
            public byte[] Message = Array.Empty<byte>();
            public string? Want;
            public int Line;
        }

        private static List<Step> Load(string path)
        {
            var steps = new List<Step>();
            string[] lines = File.ReadAllText(path, new UTF8Encoding(false, true)).Split('\n');

            for (int i = 0; i < lines.Length; i++)
            {
                string line = lines[i];
                if (line.Length == 0 || line[0] == '#')
                {
                    continue;
                }

                int space = line.IndexOf(' ');
                string verb = space < 0 ? line : line.Substring(0, space);
                string rest = space < 0 ? "" : line.Substring(space + 1);

                switch (verb)
                {
                    case "schema":
                    case "send":
                    case "want-sha256":
                        // The bench plays to one schema, sends to nobody, and checks only the states the corpus spells out.
                        break;
                    case "want":
                        Require(steps.Count > 0, path + ":" + (i + 1) + ": an expectation before any step");
                        steps[steps.Count - 1].Want = rest;
                        break;
                    default:
                        steps.Add(new Step { Verb = verb, Message = Hex(rest), Line = i + 1 });
                        break;
                }
            }

            return steps;
        }

        private static byte[] Hex(string text)
        {
            Require(text.Length % 2 == 0, "an odd number of hex digits");
            var bytes = new byte[text.Length / 2];
            for (int i = 0; i < bytes.Length; i++)
            {
                bytes[i] = byte.Parse(text.Substring(2 * i, 2), NumberStyles.AllowHexSpecifier, CultureInfo.InvariantCulture);
            }

            return bytes;
        }
    }
}
