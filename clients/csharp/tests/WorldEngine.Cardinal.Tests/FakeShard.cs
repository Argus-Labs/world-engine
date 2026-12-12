using System;
using System.Collections.Generic;
using Google.Protobuf;
using Shard.Combat;
using Frame = WorldEngine.Proto.Cardinal.V2;

namespace WorldEngine.Cardinal.Tests
{
    /// <summary>
    /// The other end of a session with the ShatterMark shard, for tests: it writes server messages
    /// with the classes stock protoc generates from the frame proto, hands them to the session
    /// through an <see cref="InMemoryTransport"/>, and reads what the session sent.
    /// </summary>
    internal sealed class FakeShard
    {
        private readonly Func<TimeSpan>? _clock;

        /// <param name="clock">What the transports' queues measure age by: the machine's clock by default.</param>
        public FakeShard(Func<TimeSpan>? clock = null)
        {
            _clock = clock;
            Client = new CombatShard();
        }

        /// <summary>The client under test, as generated code makes it.</summary>
        public CombatShard Client { get; }

        public ShardSession Session => Client.Session;

        public InMemoryTransport Transport { get; private set; } = new InMemoryTransport();

        /// <summary>The stream epoch of the shard's last hello: the process the shard is in.</summary>
        public ulong StreamEpoch { get; private set; }

        /// <summary>The reconnect token of the shard's last hello.</summary>
        public string Token { get; private set; } = "";

        /// <summary>Opens a new stream, as a client does at start and after it lost the last one.</summary>
        public void Connect()
        {
            Transport = new InMemoryTransport(_clock);
            Session.Connect(Transport);
        }

        /// <summary>
        /// The shard starts again, as a session sees it: the stream ends, the session opens a new
        /// one, and the shard's hello has the next stream epoch. See <see cref="HelloAfterRestart"/>.
        /// </summary>
        public void Restart(bool remembers)
        {
            End(StreamEnd.Unavailable);
            Connect();
            HelloAfterRestart(remembers);
        }

        /// <summary>
        /// Sends the hello of a shard that started again: the next stream epoch. A shard whose
        /// journal kept the session's sequence space remembers the session's numbers and names the
        /// token it named before; one that does not remember them names another. A shard from
        /// before the token names none either way.
        /// </summary>
        public void HelloAfterRestart(bool remembers)
        {
            bool same = remembers || Token.Length == 0;
            Hello(streamEpoch: StreamEpoch + 1, token: same ? Token : Token + ", started again");
        }

        public void Send(Frame.ServerMessage message)
        {
            Transport.Deliver(message.ToByteArray());
            Session.Poll();
        }

        /// <summary>
        /// Sends the shard's hello. The token names the sequence space the session's commands are
        /// counted in; a shard from before the token sends none.
        /// </summary>
        public void Hello(
            ulong streamEpoch = 1, Frame.HelloStatus status = Frame.HelloStatus.Ok, string message = "", string token = "")
        {
            StreamEpoch = streamEpoch;
            Token = token;
            Send(new Frame.ServerMessage
            {
                Hello = new Frame.ServerHello
                {
                    ProtocolEpoch = CombatSchema.ProtocolEpoch,
                    SchemaHash = ByteString.CopyFrom(CombatSchema.SchemaHash),
                    StreamEpoch = streamEpoch,
                    Status = status,
                    Message = message,
                    TickRate = 20,
                    ReconnectToken = ByteString.CopyFromUtf8(token),
                },
            });
        }

        /// <summary>The shard ends the session and says why, in the last message of the stream.</summary>
        public void Goodbye(Frame.GoodbyeReason reason, string message = "said the shard") =>
            Send(new Frame.ServerMessage { Goodbye = new Frame.Goodbye { Reason = reason, Message = message } });

        /// <summary>The hello the session sent on this stream.</summary>
        public Frame.ClientHello ClientHello() => Frame.ClientMessage.Parser.ParseFrom(Transport.Sent[0]).Hello;

        /// <summary>The stream ends, for the given reason, and the session notices.</summary>
        public void End(StreamEnd reason = StreamEnd.Closed)
        {
            Transport.Close(reason);
            Session.Poll();
        }

        public void Baseline(ulong tick, bool more, params Frame.TableUpserts[] tables)
        {
            var baseline = new Frame.Baseline { Tick = tick, More = more };
            baseline.Tables.Add(tables);
            Send(new Frame.ServerMessage { Baseline = baseline });
        }

        /// <summary>Connects and plays a handshake and a baseline with the given Health rows.</summary>
        public void GoLive(ulong tick, params (Entity Entity, int Current, int Max)[] health)
        {
            Connect();
            Hello();
            Baseline(tick, false, Health(health));
        }

        public void Tick(Frame.TickFrame frame) => Send(new Frame.ServerMessage { Tick = frame });

        /// <summary>Delivers a tick frame and does not poll: a client whose main thread is busy.</summary>
        public void TickUnpolled(Frame.TickFrame frame) => Transport.Deliver(new Frame.ServerMessage { Tick = frame }.ToByteArray());

        /// <summary>
        /// Sends a reply batch: replies outside a tick frame, as the shard sends them for the
        /// commands the game declared durable. See <see cref="Answer"/>.
        /// </summary>
        public void Replies(params Frame.Reply[] replies)
        {
            var batch = new Frame.ReplyBatch();
            batch.Replies.Add(replies);
            Send(new Frame.ServerMessage { Replies = batch });
        }

        /// <summary>A reply as a reply batch carries it: with the tick that answered its command.</summary>
        public static Frame.Reply Answer(ulong seq, ulong tick, Frame.ReplyCode code = Frame.ReplyCode.Ok, string message = "") =>
            new Frame.Reply { Seq = seq, Code = code, Message = message, Tick = tick };

        /// <summary>The sequence numbers of the commands the session has sent on this stream, oldest first.</summary>
        public List<ulong> CommandSeqs()
        {
            var seqs = new List<ulong>();
            foreach (byte[] sent in Transport.Sent)
            {
                Frame.ClientMessage message = Frame.ClientMessage.Parser.ParseFrom(sent);
                if (message.KindCase == Frame.ClientMessage.KindOneofCase.Command)
                {
                    seqs.Add(message.Command.Seq);
                }
            }

            return seqs;
        }

        public static Frame.TableUpserts Health(params (Entity Entity, int Current, int Max)[] rows)
        {
            var upserts = new Frame.TableUpserts { TypeId = CombatSchema.Health.Id };
            foreach ((Entity entity, int current, int max) in rows)
            {
                var row = new WireWriter();
                row.AppendSInt32(1, current);
                row.AppendSInt32(2, max);

                upserts.Indexes.Add(entity.Index);
                upserts.Generations.Add(entity.Generation);
                upserts.Rows.Add(ByteString.CopyFrom(row.Written));
            }

            return upserts;
        }

        public static Frame.TableDeletes DeleteHealth(params Entity[] entities)
        {
            var deletes = new Frame.TableDeletes { TypeId = CombatSchema.Health.Id };
            foreach (Entity entity in entities)
            {
                deletes.Indexes.Add(entity.Index);
                deletes.Generations.Add(entity.Generation);
            }

            return deletes;
        }

        public static Frame.EventBatch Damage(Entity target, int amount, bool shattered = false)
        {
            var payload = new WireWriter();
            payload.AppendEntity(1, target);
            payload.AppendSInt32(2, amount);
            payload.AppendBool(3, shattered);

            var batch = new Frame.EventBatch { TypeId = CombatSchema.DamageDealt.Id };
            batch.Payloads.Add(ByteString.CopyFrom(payload.Written));
            return batch;
        }

        public static Frame.Reply Reply(ulong seq, Frame.ReplyCode code = Frame.ReplyCode.Ok, string message = "") =>
            new Frame.Reply { Seq = seq, Code = code, Message = message };
    }
}
