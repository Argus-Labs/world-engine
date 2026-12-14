using System;
using System.Collections.Generic;
using System.Globalization;
using System.IO;
using System.Linq;
using System.Security.Cryptography;
using System.Text;
using System.Threading.Tasks;
using NUnit.Framework;

namespace WorldEngine.World.Tests
{
    /// <summary>One step of a scenario of the golden corpus. tests/conformance/doc.go describes the format.</summary>
    internal sealed class CorpusStep
    {
        public string Verb = "";
        public byte[] Message = Array.Empty<byte>();

        /// <summary>The ClientMessages the client must send by itself because of the step, in order.</summary>
        public List<byte[]> Sends = new List<byte[]>();
        public string? Want;
        public string? WantSha256;
        public int Line;

        /// <summary>Takes apart the ClientMessage of a "command" or an "ask" step.</summary>
        public void ReadCommand(out ulong seq, out uint typeId, out byte[] payload)
        {
            seq = 0;
            typeId = 0;
            payload = Array.Empty<byte>();

            var message = new WireReader(Message);
            while (message.Next())
            {
                Assert.That(message.Field, Is.EqualTo(2u), "line " + Line + ": not a command");

                WireReader command = message.ReadMessage();
                while (command.Next())
                {
                    switch (command.Field)
                    {
                        case 1:
                            seq = command.ReadUInt64();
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
    }

    /// <summary>
    /// Plays a scenario to a session nobody listens to: no handler on any table, singleton or event,
    /// which is how a game that only reads the state runs it, and the path on which the session
    /// skips what it would only do for a listener.
    /// </summary>
    internal sealed class BarePlayer
    {
        private readonly Schema _schema;
        private readonly JsonWriter _json = new JsonWriter();
        private ShardSession _session;
        private InMemoryTransport _transport = new InMemoryTransport();

        public BarePlayer(Schema schema)
        {
            _schema = schema;
            _session = new ShardSession(schema);
        }

        public SessionStatus Status => _session.Status;

        public void Play(CorpusStep step)
        {
            switch (step.Verb)
            {
                case "session":
                    _session = new ShardSession(_schema);
                    break;
                case "connect":
                    _transport = new InMemoryTransport();
                    _session.Connect(_transport);
                    break;
                case "recv":
                    _transport.Deliver(step.Message);
                    _session.Poll();
                    break;
                case "command":
                case "ask":
                    step.ReadCommand(out _, out uint typeId, out byte[] payload);
                    _session.Resend(typeId, payload);
                    break;
                case "close":
                    _transport.Close();
                    _session.Poll();
                    break;
                case "superseded":
                    _transport.Close(StreamEnd.Superseded);
                    _session.Poll();
                    break;
                case "abandon":
                    _session.AbandonPending();
                    break;
                default:
                    throw new FormatException("unknown step " + step.Verb);
            }
        }

        /// <summary>The state as canonical JSON: the "state" member of what the corpus expects.</summary>
        public string State()
        {
            _json.Reset();
            _session.State.WriteJson(_json);
            return _json.ToString();
        }
    }

    /// <summary>One file of the golden corpus.</summary>
    internal sealed class CorpusFile
    {
        public string Name = "";
        public string SchemaName = "";
        public List<CorpusStep> Steps = new List<CorpusStep>();

        public override string ToString() => Name;

        /// <summary>
        /// The corpus Go wrote: the directory WORLD_GOLDEN_CORPUS names, or tests/conformance/corpus
        /// of the repository the tests were built in. The tests read the checked-in files
        /// themselves, so that no copy can go stale.
        /// </summary>
        public static string Directory
        {
            get
            {
                string? named = Environment.GetEnvironmentVariable("WORLD_GOLDEN_CORPUS");
                if (!string.IsNullOrEmpty(named))
                {
                    return named;
                }

                for (DirectoryInfo? at = new DirectoryInfo(TestContext.CurrentContext.TestDirectory); at != null; at = at.Parent)
                {
                    string corpus = Path.Combine(at.FullName, "tests", "conformance", "corpus");
                    if (System.IO.Directory.Exists(corpus))
                    {
                        return corpus;
                    }
                }

                throw new DirectoryNotFoundException(
                    "no tests/conformance/corpus above " + TestContext.CurrentContext.TestDirectory + "; set WORLD_GOLDEN_CORPUS");
            }
        }

        public static List<CorpusFile> LoadAll()
        {
            var files = new List<CorpusFile>();
            foreach (string path in System.IO.Directory.GetFiles(Directory, "*.golden").OrderBy(p => p, StringComparer.Ordinal))
            {
                files.Add(Load(path));
            }

            return files;
        }

        public static CorpusFile Load(string path)
        {
            var file = new CorpusFile { Name = Path.GetFileNameWithoutExtension(path) };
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
                        file.SchemaName = rest;
                        break;
                    case "session":
                    case "connect":
                    case "recv":
                    case "command":
                    case "ask":
                    case "close":
                    case "superseded":
                    case "abandon":
                        file.Steps.Add(new CorpusStep { Verb = verb, Message = Convert.FromHexString(rest), Line = i + 1 });
                        break;
                    case "send":
                        file.Steps[file.Steps.Count - 1].Sends.Add(Convert.FromHexString(rest));
                        break;
                    case "want":
                        file.Steps[file.Steps.Count - 1].Want = rest;
                        break;
                    case "want-sha256":
                        file.Steps[file.Steps.Count - 1].WantSha256 = rest;
                        break;
                    default:
                        throw new FormatException(path + ":" + (i + 1) + ": unknown line \"" + verb + "\"");
                }
            }

            foreach (CorpusStep step in file.Steps)
            {
                if (step.Want == null && step.WantSha256 == null)
                {
                    throw new FormatException(path + ":" + step.Line + ": the step has no expectation");
                }
            }

            return file;
        }
    }

    /// <summary>
    /// Plays a scenario of the corpus to a real <see cref="ShardSession"/> through an
    /// <see cref="InMemoryTransport"/>, and reports what the session holds after each step in the
    /// form the corpus expects: tests/conformance/client.go is the reference this mirrors.
    /// </summary>
    internal sealed class CorpusPlayer
    {
        private readonly Schema _schema;
        private readonly List<string> _trace = new List<string>();
        private readonly List<Sent> _commands = new List<Sent>();
        private readonly JsonWriter _json = new JsonWriter();
        private ShardSession _session = null!;
        private InMemoryTransport _transport = new InMemoryTransport();

        public CorpusPlayer(Schema schema)
        {
            _schema = schema;
            Start();
        }

        /// <summary>A new session takes the place of the one so far, and the player listens to all of it.</summary>
        private void Start()
        {
            _trace.Clear();
            _commands.Clear();
            _transport = new InMemoryTransport();
            _session = new ShardSession(_schema);
            _session.StatusChanged += status => _trace.Add("status " + status.ToString().ToLowerInvariant());
            _session.BaselineApplied += () => _trace.Add("baseline");
            _session.RunReset += () => _trace.Add("reset");
            _session.StreamEpochChanged += () => _trace.Add("epoch");
            _session.SequenceSpaceChanged += () => _trace.Add("space");
            _session.CommandResent += seq => _trace.Add("resend " + Number(seq));
            _session.GoodbyeReceived += goodbye => _trace.Add(
                "goodbye " + ((int)goodbye.Reason).ToString(CultureInfo.InvariantCulture) + " " + goodbye.End.ToString().ToLowerInvariant());
            _session.FrameApplied += frame => _trace.Add(
                "frame " + Number(frame.Tick) + " skipped " + Number(frame.TicksSkipped));
            _session.EventReceived += (type, payload) =>
            {
                var json = new JsonWriter();
                type.WriteJson(json, payload);
                _trace.Add("event " + type.Name + " " + json);
            };
            _session.CommandCompleted += (seq, result) =>
            {
                // The session reports an outcome before it completes the task.
                Sent command = _commands.Single(c => c.Seq == seq && c.Reported == null);
                Assert.That(command.Task.IsCompleted, Is.False, "command " + seq + " completed before it was reported");
                command.Reported = result;

                // Only a reply from the shard has a message that is the same for every client.
                string entry = "done " + Number(seq) + " " + ((int)result.Code).ToString(CultureInfo.InvariantCulture);
                _trace.Add(result.Code < 0 ? entry : entry + " " + Quote(result.Message));
            };

            foreach (Table table in _session.State.Tables)
            {
                table.AnyChange += (t, entity, change) => _trace.Add(Verb(change) + " " + t.Type.Name + " " + entity);
            }

            foreach (Singleton singleton in _session.State.Singletons)
            {
                singleton.AnyChange += s => _trace.Add("set " + s.Type.Name);
            }
        }

        public ShardSession Session => _session;

        /// <summary>How many things the player has checked besides the expectation of each step.</summary>
        public int Checks { get; private set; }

        /// <summary>Plays one step and returns what the session then holds.</summary>
        public string Play(CorpusStep step)
        {
            // How many messages the step itself makes the session send. Whatever it sends beyond
            // them it sends by itself, and the corpus says exactly which messages those are.
            int own = 0;
            int before = _transport.Sent.Count;

            switch (step.Verb)
            {
                case "session":
                    Start();
                    before = 0;
                    break;
                case "connect":
                    _transport = new InMemoryTransport();
                    before = 0;
                    own = 1;
                    _session.Connect(_transport);
                    CheckSent(step, 1);
                    break;
                case "recv":
                    _transport.Deliver(step.Message);
                    _session.Poll();
                    break;
                case "command":
                    own = 1;
                    Command(step);
                    break;
                case "ask":
                    Ask(step);
                    break;
                case "close":
                    _transport.Close();
                    _session.Poll();
                    break;
                case "superseded":
                    _transport.Close(StreamEnd.Superseded);
                    _session.Poll();
                    break;
                case "abandon":
                    _session.AbandonPending();
                    break;
                default:
                    throw new FormatException("unknown step " + step.Verb);
            }

            CheckSelfSent(step, before + own);

            return Holds();
        }

        /// <summary>
        /// Asks for the command the step holds and requires the session to hold it back: nothing
        /// sent, no sequence number spent, and the result that says so, at once.
        /// </summary>
        private void Ask(CorpusStep step)
        {
            step.ReadCommand(out _, out uint typeId, out byte[] payload);

            int sent = _transport.Sent.Count;
            int waiting = _session.PendingCommands;
            Task<Result> task = _session.Resend(typeId, payload);

            Assert.That(task.IsCompleted, Is.True, "line " + step.Line + ": the session did not answer at once");
            Assert.That(task.Result.Code, Is.EqualTo(ResultCode.Backlog), "line " + step.Line);
            Assert.That(_transport.Sent, Has.Count.EqualTo(sent), "line " + step.Line + ": the session sent the command");
            Assert.That(_session.PendingCommands, Is.EqualTo(waiting), "line " + step.Line + ": commands waiting");
            Checks += 4;

            _trace.Add("unsent " + ((int)task.Result.Code).ToString(CultureInfo.InvariantCulture));
        }

        /// <summary>
        /// Requires the messages the session sent by itself in the step, which are those after the
        /// first <paramref name="from"/> of its transport, to be the step's "send" lines exactly.
        /// </summary>
        private void CheckSelfSent(CorpusStep step, int from)
        {
            var sent = new List<string>();
            for (int i = from; i < _transport.Sent.Count; i++)
            {
                sent.Add(Convert.ToHexStringLower(_transport.Sent[i]));
            }

            Assert.That(
                sent,
                Is.EqualTo(step.Sends.Select(message => Convert.ToHexStringLower(message)).ToList()),
                "line " + step.Line + ": the messages the session sent by itself after \"" + step.Verb + "\"");
            Checks++;
        }

        /// <summary>
        /// Sends the command the step holds, decoded from the bytes Go wrote and encoded again by the
        /// generated code, and requires the session to send those very bytes.
        /// </summary>
        private void Command(CorpusStep step)
        {
            step.ReadCommand(out ulong seq, out uint typeId, out byte[] payload);

            int sent = _transport.Sent.Count;
            Task<Result> task = _session.Resend(typeId, payload);

            Assert.That(task.IsCompleted, Is.False, "line " + step.Line + ": the command was not sent");
            _commands.Add(new Sent(seq, task));
            CheckSent(step, sent + 1);
        }

        private void CheckSent(CorpusStep step, int count)
        {
            Assert.That(_transport.Sent, Has.Count.EqualTo(count), "line " + step.Line + ": messages sent");
            Assert.That(
                Convert.ToHexStringLower(_transport.Sent[count - 1]),
                Is.EqualTo(Convert.ToHexStringLower(step.Message)),
                "line " + step.Line + ": the bytes the session sent for \"" + step.Verb + "\"");
            Checks += 2;
        }

        private string Holds()
        {
            // A command is waiting until its task is done, and its task holds what the session reported.
            var pending = new List<ulong>();
            foreach (Sent command in _commands)
            {
                if (!command.Task.IsCompleted)
                {
                    Assert.That(command.Reported, Is.Null, "command " + command.Seq + " was reported and its task is not done");
                    pending.Add(command.Seq);
                    continue;
                }

                Assert.That(command.Reported, Is.Not.Null, "command " + command.Seq + " completed unreported");
                Assert.That(command.Task.Result.Code, Is.EqualTo(command.Reported!.Value.Code), "command " + command.Seq);
                Assert.That(command.Task.Result.Message, Is.EqualTo(command.Reported!.Value.Message), "command " + command.Seq);
                Checks += 3;
            }

            _commands.RemoveAll(c => c.Task.IsCompleted);
            pending.Sort();

            Assert.That(_session.PendingCommands, Is.EqualTo(pending.Count), "commands waiting");
            Checks++;

            _json.Reset();
            _json.BeginObject();
            _json.Name("status");
            _json.Value(_session.Status.ToString().ToLowerInvariant());

            bool faulted = _session.Status == SessionStatus.Faulted;
            if (!faulted)
            {
                _json.Name("streamEpoch");
                _json.Value(_session.StreamEpoch);
                _json.Name("tickRate");
                _json.Value(_session.TickRate);
                _json.Name("helloStatus");
                _json.Value(_session.HelloStatus);
            }

            _json.Name("pending");
            _json.BeginArray();
            foreach (ulong seq in pending)
            {
                _json.Value(seq);
            }

            _json.EndArray();

            // What a malformed message left behind is not defined.
            if (!faulted)
            {
                _json.Name("trace");
                _json.BeginArray();
                foreach (string entry in _trace)
                {
                    _json.Value(entry);
                }

                _json.EndArray();
                _json.Name("state");
                _session.State.WriteJson(_json);
            }

            _json.EndObject();
            _trace.Clear();

            return _json.ToString();
        }

        /// <summary>
        /// A command the player sent. Its number does not name it for ever: sequence numbers start
        /// again when the shard starts another sequence space for the session.
        /// </summary>
        private sealed class Sent
        {
            public readonly ulong Seq;
            public readonly Task<Result> Task;
            public Result? Reported;

            public Sent(ulong seq, Task<Result> task)
            {
                Seq = seq;
                Task = task;
            }
        }

        public static string Sha256(string text) => Convert.ToHexStringLower(SHA256.HashData(Encoding.UTF8.GetBytes(text)));

        private static string Verb(RowChange change)
        {
            switch (change)
            {
                case RowChange.Added: return "add";
                case RowChange.Updated: return "update";
                default: return "remove";
            }
        }

        private static string Number(ulong value) => value.ToString(CultureInfo.InvariantCulture);

        private static string Quote(string text)
        {
            var json = new JsonWriter();
            json.Value(text);
            return json.ToString();
        }
    }
}
