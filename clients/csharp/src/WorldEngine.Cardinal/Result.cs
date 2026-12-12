using System.Globalization;

namespace WorldEngine.Cardinal
{
    /// <summary>
    /// How a command ended. The values from <see cref="Unspecified"/> up are the shard's reply
    /// codes, as they travel; a code this client does not know keeps its number and is a failure.
    /// The negative values never travel: they are how the client reports a command that got no
    /// reply.
    /// </summary>
    public enum ResultCode
    {
        /// <summary>
        /// The shard ended the stream because a newer session of the same identity replaced it:
        /// another device, or another instance of the application. The command may or may not have
        /// run, and this session will not be told.
        /// </summary>
        Superseded = -8,

        /// <summary>
        /// The command was not sent: its sequence number would be <see cref="ShardSession.Window"/>
        /// or more above that of the oldest command still waiting for a reply, which is further than
        /// the shard remembers. Send it again once that command has its reply.
        /// </summary>
        Backlog = -7,

        /// <summary>
        /// The shard started another sequence space for this client: it no longer remembers the
        /// command's number, because it forgot the client or another instance of the client's
        /// identity took its place. The command may or may not have run.
        /// </summary>
        SequenceLost = -6,

        /// <summary>The session was closed before a reply arrived.</summary>
        Closed = -5,

        /// <summary>The shard refused the handshake, so the command cannot be answered.</summary>
        Refused = -4,

        /// <summary>
        /// The shard started again, under a new stream epoch, and did not go on in this client's
        /// sequence space: its journal does not hold the space, or the shard keeps none. The
        /// command's sequence number means nothing any more. A shard that tells a client its own
        /// token back after a restart does not fail the command this way: the session sends it
        /// again, and it gets a reply.
        /// </summary>
        StreamEpochChanged = -3,

        /// <summary>
        /// The stream was closed for a fault, or the application gave the command up
        /// (<see cref="ShardSession.AbandonPending"/>), before a reply arrived. The command may or
        /// may not have run. A stream that merely ends does not fail a command: it waits for the
        /// next stream, which says whether the shard still knows it.
        /// </summary>
        Disconnected = -2,

        /// <summary>The command was not sent: the handshake has not completed.</summary>
        NotConnected = -1,

        Unspecified = 0,

        /// <summary>
        /// The command was accepted. Its effects are in the frame that carried the reply. The reply
        /// to a durable command arrives in a reply batch, after the frame that carried its effects.
        /// </summary>
        Ok = 1,

        /// <summary>The game rejected the command. The message is the game's, for the player.</summary>
        Rejected = 2,

        /// <summary>The command failed inside the shard.</summary>
        Internal = 3,

        /// <summary>No system handled the command.</summary>
        Unhandled = 4,

        /// <summary>This sender may not send this command.</summary>
        Forbidden = 5,

        /// <summary>The shard has no command with this type ID.</summary>
        Unknown = 6,

        /// <summary>The payload is not a valid encoding of the command.</summary>
        Malformed = 7,

        /// <summary>
        /// The shard did not take the command: the sender is over its rate limit. The command did
        /// not run. Send it again later, as a new command.
        /// </summary>
        Throttled = 8,

        /// <summary>
        /// The command's sequence number is older than the shard remembers. The shard did not run
        /// it now and cannot say whether it ran before. A session never sends such a command
        /// itself: see <see cref="ShardSession.Window"/>.
        /// </summary>
        Expired = 9,
    }

    /// <summary>The outcome of one command.</summary>
    public readonly struct Result
    {
        private readonly string? _message;

        public Result(ResultCode code, string? message)
        {
            Code = code;
            _message = message;
        }

        public ResultCode Code { get; }

        /// <summary>Text for the sender. The shard sets it when the game rejects a command.</summary>
        public string Message => _message ?? "";

        /// <summary>Whether the shard accepted the command.</summary>
        public bool Ok => Code == ResultCode.Ok;

        /// <summary>
        /// Why the command failed, for showing: the message when there is one, and otherwise a word
        /// for the code. It is empty when the command was accepted.
        /// </summary>
        public string Error
        {
            get
            {
                if (Ok)
                {
                    return "";
                }

                return string.IsNullOrEmpty(_message) ? Describe(Code) : _message!;
            }
        }

        public override string ToString() => Ok ? "ok" : Describe(Code) + (string.IsNullOrEmpty(_message) ? "" : ": " + _message);

        private static string Describe(ResultCode code)
        {
            switch (code)
            {
                case ResultCode.Superseded: return "superseded";
                case ResultCode.Backlog: return "too many commands wait for a reply";
                case ResultCode.SequenceLost: return "sequence lost";
                case ResultCode.Closed: return "closed";
                case ResultCode.Refused: return "refused";
                case ResultCode.StreamEpochChanged: return "stream epoch changed";
                case ResultCode.Disconnected: return "disconnected";
                case ResultCode.NotConnected: return "not connected";
                case ResultCode.Unspecified: return "unspecified";
                case ResultCode.Ok: return "ok";
                case ResultCode.Rejected: return "rejected";
                case ResultCode.Internal: return "internal";
                case ResultCode.Unhandled: return "unhandled";
                case ResultCode.Forbidden: return "forbidden";
                case ResultCode.Unknown: return "unknown command";
                case ResultCode.Malformed: return "malformed";
                case ResultCode.Throttled: return "throttled";
                case ResultCode.Expired: return "expired";
                default: return "code " + ((int)code).ToString(CultureInfo.InvariantCulture);
            }
        }
    }
}
