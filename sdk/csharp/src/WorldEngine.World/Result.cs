using System.Globalization;

namespace WorldEngine.World
{
    /// <summary>
    /// Outcome code for a player command. Values 0–4 match the Slim v4 wire <c>ReplyCode</c>;
    /// <see cref="Disconnected"/> (5) is produced client-side when the session ends before a reply arrives.
    /// </summary>
    public enum ReplyCode : byte
    {
        /// <summary>The command succeeded. Its state effects are applied in the same tick frame.</summary>
        Ok = 0,

        /// <summary>The game rejected the command via <c>Cmd.Reject</c>.</summary>
        Rejected = 1,

        /// <summary>The shard rejected a malformed or unknown command payload.</summary>
        BadRequest = 2,

        /// <summary>No system handled this command type during the tick.</summary>
        Unhandled = 3,

        /// <summary>The command failed with an internal error on the shard.</summary>
        Internal = 4,

        /// <summary>The session was not connected or ended before a reply arrived.</summary>
        Disconnected = 5,
    }

    /// <summary>The outcome of one command.</summary>
    public readonly struct Result
    {
        private readonly string? _message;

        public Result(ReplyCode code, string? message = null)
        {
            Code = code;
            _message = message;
        }

        public ReplyCode Code { get; }

        /// <summary>Human-readable message from the shard or client. Empty when unset.</summary>
        public string Message => _message ?? string.Empty;

        /// <summary>True when <see cref="Code"/> is <see cref="ReplyCode.Ok"/>.</summary>
        public bool Ok => Code == ReplyCode.Ok;

        /// <summary>
        /// Empty on success; otherwise <see cref="Message"/> if present or a short description of <see cref="Code"/>.
        /// </summary>
        public string Error
        {
            get
            {
                if (Ok)
                {
                    return string.Empty;
                }

                return string.IsNullOrEmpty(_message) ? Describe(Code) : _message!;
            }
        }

        public override string ToString()
        {
            if (Ok)
            {
                return "ok";
            }

            return string.IsNullOrEmpty(_message) ? Describe(Code) : Describe(Code) + ": " + _message;
        }

        private static string Describe(ReplyCode code)
        {
            switch (code)
            {
                case ReplyCode.Ok: return "ok";
                case ReplyCode.Rejected: return "rejected";
                case ReplyCode.BadRequest: return "bad request";
                case ReplyCode.Unhandled: return "unhandled";
                case ReplyCode.Internal: return "internal";
                case ReplyCode.Disconnected: return "disconnected";
                default: return "code " + ((int)code).ToString(CultureInfo.InvariantCulture);
            }
        }
    }
}
