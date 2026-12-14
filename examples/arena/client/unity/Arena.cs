#nullable enable
using System;
using Shard.Game;
using UnityEngine;
using WorldEngine.World;
using WorldEngine.World.Unity;

// Attach to an empty object in a blank scene. Use a distinct player per instance.
public sealed class Arena : MonoBehaviour
{
    public string Address = "http://127.0.0.1:8080";
    public string Player = "unity";
    private GameShard? _game;
    private Prediction<int, int>? _movement;
    private Material _material = null!;
    private GameObject _prize = null!;
    private string _status = "Connecting";
    private bool _joining;

    private async void Start()
    {
        try
        {
            Application.runInBackground = true;
            Application.targetFrameRate = 60;
            var runner = gameObject.AddComponent<WorldRunner>();
            var client = runner.Create(GameShard.Project, _ => Address, Player);
            await client.SignInAsync(destroyCancellationToken);
            var game = await client.ConnectAsync<GameShard>(destroyCancellationToken);
            var seats = game.State.Table<Local>();
            bool IsMine(Racer row) => seats.Count != 0 && seats.Rows[0].Side == row.Side;
            var movement = new Prediction<int, int>(game.Game.Move, (x, step, _) => x + step);
            game.Session.BaselineApplied += movement.Reset;
            game.Session.RunReset += movement.Reset;
            BuildTrack();
            int confirmedX = 0;
            var views = runner.Bind<Racer>(game, _ => Shape(PrimitiveType.Sphere, Color.white),
                (obj, row) =>
                {
                    bool mine = IsMine(row);
                    if (mine) confirmedX = row.X;
                    Paint(obj, mine ? new Color(.25f, .95f, .8f) : new Color(1, .42f, .28f));
                });
            views.DelayTicks = 4;
            views.Interpolate = (obj, a, b, alpha) =>
            {
                float x = IsMine(b) ? movement.Sample(confirmedX) : Mathf.Lerp(a.X, b.X, alpha);
                obj.transform.position = new Vector3(x, .55f, 0);
            };
            _movement = movement;
            _game = game;
        }
        catch (Exception error) { _status = error.Message; }
    }

    private async void Update()
    {
        if (_game == null || _movement == null) return;
        if (_game.Session.Status != SessionStatus.Live)
        {
            _status = _game.Session.Status.ToString();
            return;
        }
        // Join only when a fresh baseline or a reset left us without a seat.
        var seats = _game.State.Table<Local>();
        if (seats.Count == 0)
        {
            if (_joining) return;
            _joining = true;
            _status = "Joining";
            var result = await _game.Game.Join();
            _joining = false;
            if (!result.Ok && _game.Session.Status == SessionStatus.Live)
            {
                _status = result.Message;
                _game.Session.Close();
                _game = null;
            }
            return;
        }
        int winner = _game.State.Singleton<Prize>().Value.Winner;
        _prize.SetActive(winner == 0);
        string goal = winner == 0 ? "Take the gold" : winner == seats.Rows[0].Side ? "You won" : "Rival won";
        _status = goal + "    /    You are mint    /    " + _game.State.Table<Racer>().Count + " in view";
        int direction = Input.GetKeyDown(KeyCode.LeftArrow) ? -1 : Input.GetKeyDown(KeyCode.RightArrow) ? 1 : 0;
        if (direction != 0) await _movement.Submit(_game.State.Tick, direction);
    }

    private void OnGUI()
    {
        var style = new GUIStyle(GUI.skin.label) { fontSize = 20, alignment = TextAnchor.MiddleCenter };
        GUI.Label(new Rect(0, 36, Screen.width, 38), _status, style);
        GUI.Label(new Rect(0, Screen.height - 80, Screen.width, 38), "Move with the left and right arrows", style);
    }

    private void BuildTrack()
    {
        var camera = Camera.main ?? gameObject.AddComponent<Camera>();
        camera.orthographic = true;
        camera.orthographicSize = Mathf.Max(4, 10 / camera.aspect);
        camera.transform.position = new Vector3(0, 7, -11);
        camera.transform.LookAt(Vector3.zero);
        camera.clearFlags = CameraClearFlags.SolidColor;
        camera.backgroundColor = new Color(.065f, .075f, .16f);
        _material = new Material(Resources.Load<Shader>("Track"));
        for (int x = -8; x <= 8; ++x)
        {
            var pad = Shape(PrimitiveType.Cube, new Color(.29f, .31f, .55f));
            pad.transform.localScale = new Vector3(.92f, .38f, 1.5f);
            pad.transform.position = new Vector3(x, -.2f, 0);
        }
        _prize = Shape(PrimitiveType.Cube, new Color(1, .8f, .24f));
        _prize.transform.position = Vector3.up * .76f;
        _prize.transform.localScale = Vector3.one * .6f;
        _prize.transform.rotation = Quaternion.Euler(0, 45, 45);
    }

    private GameObject Shape(PrimitiveType type, Color color)
    {
        var obj = GameObject.CreatePrimitive(type);
        obj.transform.SetParent(transform);
        obj.GetComponent<Renderer>().sharedMaterial = _material;
        Paint(obj, color);
        return obj;
    }

    private static void Paint(GameObject obj, Color color)
    {
        var properties = new MaterialPropertyBlock();
        properties.SetColor("_Color", color);
        obj.GetComponent<Renderer>().SetPropertyBlock(properties);
    }

    private void OnDestroy() { if (_material) Destroy(_material); }
}
