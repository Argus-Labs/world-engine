namespace WorldEngine.World
{
    /// <summary>Public project defaults generated from world.toml. Endpoints are selected at runtime.</summary>
    public sealed class WorldProject
    {
        public WorldProject(string gameId, string authUrl)
        {
            GameId = gameId;
            AuthUrl = authUrl;
        }

        public string GameId { get; }
        public string AuthUrl { get; }
    }

    /// <summary>The connection surface shared by generated game bindings.</summary>
    public interface IWorldShard
    {
        string GameId { get; }
        string ShardId { get; }
        ShardSession Session { get; }
    }
}
