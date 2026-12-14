using System;
using System.Net;
using System.Net.Http;
using System.Net.Http.Headers;
using System.Text;
using System.Threading;
using System.Threading.Tasks;
using Grpc.Core;
using Newtonsoft.Json.Linq;

namespace WorldEngine.World.Grpc
{
    /// <summary>Optional platform credential storage. A null value deletes the login.</summary>
    public interface IWorldLoginStore
    {
        string? Load(string origin, string gameId);
        void Save(string origin, string gameId, string? sessionToken);
    }

    /// <summary>Player identity for the sign-in screen. The server verifies the game token.</summary>
    public sealed class WorldAccount
    {
        internal WorldAccount(string id) => Id = id;
        public string Id { get; }
    }

    internal sealed class Grant
    {
        internal Grant(string id, Metadata headers, DateTimeOffset expires)
        {
            Account = new WorldAccount(id);
            Headers = headers;
            Expires = expires;
            RenewAt = expires - TimeSpan.FromSeconds(Math.Min(60, (expires - DateTimeOffset.UtcNow).TotalSeconds / 2));
        }

        internal WorldAccount Account { get; }
        internal Metadata Headers { get; }
        internal DateTimeOffset Expires { get; }
        internal DateTimeOffset RenewAt { get; }
    }

    /// <summary>One account provider per WorldClient. The game never passes credentials to a shard.</summary>
    public sealed class WorldAuth
    {
        private static readonly HttpClient DefaultHttp = new HttpClient(new HttpClientHandler
        {
            UseCookies = false,
            AllowAutoRedirect = false
        }) { Timeout = TimeSpan.FromSeconds(15) };

        private readonly string? _dev;
        private readonly string _origin = "";
        private readonly Action<string>? _browser;
        private readonly IWorldLoginStore? _store;
        private readonly HttpClient _http = DefaultHttp;
        private string? _login;

        private WorldAuth(string id, string gameId = "")
        {
            _dev = id?.Trim() ?? throw new ArgumentNullException(nameof(id));
            GameId = gameId;
        }

        private WorldAuth(WorldProject project, Action<string> browser, IWorldLoginStore? store, HttpClient? http)
        {
            if (string.IsNullOrWhiteSpace(project.GameId)) throw new ArgumentException("Missing Argus game ID.");
            _origin = WebAddress(project.AuthUrl).TrimEnd('/');
            if (_origin.Contains("?") || _origin.Contains("#"))
                throw new ArgumentException("Use the Argus service root without a query or fragment.");
            GameId = project.GameId;
            _browser = browser ?? throw new ArgumentNullException(nameof(browser));
            _store = store;
            _http = http ?? DefaultHttp;
        }

        public static WorldAuth DevPlayer(string id) => new WorldAuth(id);

        /// <summary>Use a system browser for Argus sign-in. A supplied HTTP client remains caller-owned.</summary>
        public static WorldAuth Argus(WorldProject project, Action<string> openBrowser,
            IWorldLoginStore? store = null, HttpClient? http = null) =>
            new WorldAuth(project, openBrowser, store, http);

        public static WorldAuth ForProject(WorldProject project, string devPlayer, Action<string> openBrowser,
            IWorldLoginStore? store = null) =>
            project.AuthUrl.Length == 0 ? new WorldAuth(devPlayer, project.GameId) : Argus(project, openBrowser, store);

        internal string GameId { get; } = "";
        internal bool CanRefresh => _dev == null;

        internal void SignOut()
        {
            _login = null;
            _store?.Save(_origin, GameId, null);
        }

        internal async Task<Grant> SignInAsync(CancellationToken ct)
        {
            ct.ThrowIfCancellationRequested();
            if (_dev != null)
                return new Grant(_dev, SessionHeaders.DevPlayer(_dev), DateTimeOffset.MaxValue);

            _login ??= _store?.Load(_origin, GameId);
            if (_login != null)
            {
                try { return await RefreshAsync(ct); }
                catch (UnauthorizedAccessException)
                {
                    ct.ThrowIfCancellationRequested();
                    // A game-token rejection alone does not invalidate a platform login.
                    using var request = new HttpRequestMessage(HttpMethod.Get, _origin + "/auth/get-session");
                    request.Headers.Authorization = new AuthenticationHeaderValue("Bearer", _login);
                    using var response = await _http.SendAsync(request, ct);
                    response.EnsureSuccessStatusCode();
                    string session = await response.Content.ReadAsStringAsync();
                    ct.ThrowIfCancellationRequested();
                    if (session.Trim() != "null") throw;
                    SignOut();
                }
            }

            var handoff = await Post("auth-handoff", Game(), null, ct);
            var proof = new JObject
            {
                ["handoffId"] = Required(handoff, "handoffId"),
                ["retrievalSecret"] = Required(handoff, "retrievalSecret")
            };
            ct.ThrowIfCancellationRequested();
            _browser!(WebAddress(Required(handoff, "browserUrl")));
            for (int attempt = 0; attempt < 120; attempt++)
            {
                var result = await Post("auth-handoff/status", proof, null, ct);
                switch (Required(result, "status"))
                {
                    case "pending":
                        await Task.Delay(1000, ct);
                        break;
                    case "success":
                        string login = Required(result, "sessionToken");
                        ct.ThrowIfCancellationRequested();
                        _store?.Save(_origin, GameId, login);
                        _login = login;
                        return await RefreshAsync(ct);
                    default:
                        throw new UnauthorizedAccessException("Argus sign-in ended. Start sign-in again.");
                }
            }
            throw new TimeoutException("Argus sign-in timed out.");
        }

        internal async Task<Grant> RefreshAsync(CancellationToken ct)
        {
            var response = await Post("game-token", Game(), _login, ct);
            string token = Required(response, "token");
            // These claims are hints for local account display and scheduling only.
            string[] parts = token.Split('.');
            if (parts.Length != 3) throw new FormatException("Expected an Argus game token.");
            string payload = parts[1].Replace('-', '+').Replace('_', '/');
            payload = payload.PadRight((payload.Length + 3) / 4 * 4, '=');
            var claims = JObject.Parse(Encoding.UTF8.GetString(Convert.FromBase64String(payload)));
            if (Required(claims, "aud") != GameId || claims["exp"]?.Type != JTokenType.Integer)
                throw new UnauthorizedAccessException("Invalid game token audience or lifetime.");
            var expiry = DateTimeOffset.FromUnixTimeSeconds((long)claims["exp"]!);
            if (expiry <= DateTimeOffset.UtcNow) throw new UnauthorizedAccessException("Game token expired.");
            return new Grant(Required(claims, "sub"), SessionHeaders.Bearer(token), expiry);
        }

        private JObject Game() => new JObject { ["gameId"] = GameId };

        private async Task<JObject> Post(string path, JObject body, string? login, CancellationToken ct)
        {
            using var request = new HttpRequestMessage(HttpMethod.Post, _origin + "/auth/" + path);
            request.Content = new StringContent(body.ToString(), Encoding.UTF8, "application/json");
            if (login != null) request.Headers.Authorization = new AuthenticationHeaderValue("Bearer", login);
            using var response = await _http.SendAsync(request, ct);
            ct.ThrowIfCancellationRequested();
            if (response.StatusCode == HttpStatusCode.Unauthorized)
                throw new UnauthorizedAccessException("Argus sign-in required.");
            response.EnsureSuccessStatusCode();
            string json = await response.Content.ReadAsStringAsync();
            ct.ThrowIfCancellationRequested();
            return JObject.Parse(json);
        }

        private static string WebAddress(string value)
        {
            if (!Uri.TryCreate(value, UriKind.Absolute, out var uri) ||
                !(uri.Scheme == Uri.UriSchemeHttps || uri.Scheme == Uri.UriSchemeHttp && uri.IsLoopback) ||
                uri.UserInfo.Length != 0)
                throw new ArgumentException("Expected HTTPS or loopback HTTP for Argus.");
            return value;
        }

        private static string Required(JObject response, string key) =>
            response[key]?.Type == JTokenType.String && !string.IsNullOrWhiteSpace((string?)response[key])
                ? (string)response[key]! : throw new FormatException("Missing Argus field " + key);
    }
}
