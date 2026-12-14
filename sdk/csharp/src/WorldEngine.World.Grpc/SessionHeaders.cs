using Grpc.Core;

namespace WorldEngine.World.Grpc
{
    /// <summary>Player credentials for a new <see cref="GrpcTransport"/>.</summary>
    public static class SessionHeaders
    {
        /// <summary>Names a local player on a development server.</summary>
        public static Metadata DevPlayer(string id) => new Metadata { { "x-player-id", id } };

        /// <summary>
        /// Use a current game token from the sign-in provider, without the Bearer prefix.
        /// Create fresh headers when reconnecting after a token refresh.
        /// </summary>
        public static Metadata Bearer(string token) => new Metadata { { "authorization", "Bearer " + token } };
    }
}
