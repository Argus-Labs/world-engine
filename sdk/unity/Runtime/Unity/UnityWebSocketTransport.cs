#nullable enable
using System;
using System.Threading;
using System.Threading.Tasks;
#if UNITY_WEBGL && !UNITY_EDITOR
using System.Collections.Generic;
using System.IO;
using System.Runtime.InteropServices;
using AOT;
#endif

namespace WorldEngine.World.Unity
{
    /// <summary>
    /// Creates the platform-appropriate <see cref="ITransport"/> for Unity:
    /// browser <c>WebSocket</c> via <c>WorldWebSocket.jslib</c> on WebGL builds, and pure-BCL
    /// <see cref="WebSocketTransport"/> in the Editor and on Desktop/Mobile targets.
    /// </summary>
    public static class UnityWebSocketTransport
    {
        public static ITransport Create()
        {
#if UNITY_WEBGL && !UNITY_EDITOR
            return new WebGLWebSocketTransport();
#else
            return new WebSocketTransport();
#endif
        }

#if UNITY_WEBGL && !UNITY_EDITOR
        private sealed class WebGLWebSocketTransport : ITransport
        {
            private delegate void OpenCallback(int id);
            private delegate void MessageCallback(int id, IntPtr dataPtr, int length);
            private delegate void CloseCallback(int id, int code, IntPtr reasonPtr);

            private static readonly Dictionary<int, WebGLWebSocketTransport> Active =
                new Dictionary<int, WebGLWebSocketTransport>();

            private static readonly OpenCallback OnOpenDelegate = HandleOpen;
            private static readonly MessageCallback OnMessageDelegate = HandleMessage;
            private static readonly CloseCallback OnCloseDelegate = HandleClose;

            [DllImport("__Internal")]
            private static extern int WorldWS_Connect(string url, OpenCallback onOpen, MessageCallback onMsg, CloseCallback onClose);

            [DllImport("__Internal")]
            private static extern int WorldWS_Send(int id, byte[] data, int length);

            [DllImport("__Internal")]
            private static extern void WorldWS_Close(int id, int code, string reason);

            private int _id;
            private TaskCompletionSource<bool>? _connectTcs;
            private bool _closed;
            private bool _disposed;

            public event Action<byte[]>? MessageReceived;
            public event Action<StreamEnd>? Closed;

            public Task ConnectAsync(Uri uri, CancellationToken ct = default)
            {
                if (uri == null) throw new ArgumentNullException(nameof(uri));
                if (_disposed) throw new ObjectDisposedException(nameof(WebGLWebSocketTransport));

                var tcs = new TaskCompletionSource<bool>();
                _connectTcs = tcs;

                _id = WorldWS_Connect(uri.ToString(), OnOpenDelegate, OnMessageDelegate, OnCloseDelegate);
                Active[_id] = this;

                if (ct.CanBeCanceled)
                {
                    ct.Register(() =>
                    {
                        if (tcs.TrySetCanceled(ct))
                        {
                            _ = CloseAsync(WebSocketCloseCodes.Normal, "cancelled", CancellationToken.None);
                        }
                    });
                }

                return tcs.Task;
            }

            public Task SendAsync(ReadOnlyMemory<byte> payload, CancellationToken ct = default)
            {
                if (_disposed || _closed || _id == 0)
                {
                    throw new IOException("WebGL WebSocket is not open.");
                }

                byte[] data = payload.ToArray();
                if (WorldWS_Send(_id, data, data.Length) == 0)
                {
                    throw new IOException("WebGL WebSocket send failed.");
                }

                return Task.CompletedTask;
            }

            public Task CloseAsync(int code = WebSocketCloseCodes.Normal, string reason = "", CancellationToken ct = default)
            {
                if (_id != 0)
                {
                    int id = _id;
                    _id = 0;
                    Active.Remove(id);
                    WorldWS_Close(id, code, reason ?? string.Empty);
                }

                RaiseClosed(StreamEnd.FromClose(code, reason));
                return Task.CompletedTask;
            }

            public void Dispose()
            {
                if (_disposed) return;
                _disposed = true;
                _ = CloseAsync(WebSocketCloseCodes.Normal, string.Empty, CancellationToken.None);
            }

            private void RaiseClosed(StreamEnd end)
            {
                if (_closed) return;
                _closed = true;
                _connectTcs?.TrySetException(new IOException("WebGL WebSocket closed before open: " + end));
                Closed?.Invoke(end);
            }

            [MonoPInvokeCallback(typeof(OpenCallback))]
            private static void HandleOpen(int id)
            {
                if (Active.TryGetValue(id, out WebGLWebSocketTransport? transport))
                {
                    transport._connectTcs?.TrySetResult(true);
                }
            }

            [MonoPInvokeCallback(typeof(MessageCallback))]
            private static void HandleMessage(int id, IntPtr dataPtr, int length)
            {
                if (!Active.TryGetValue(id, out WebGLWebSocketTransport? transport)) return;
                byte[] copy = length == 0 ? Array.Empty<byte>() : new byte[length];
                if (length > 0)
                {
                    Marshal.Copy(dataPtr, copy, 0, length);
                }

                transport.MessageReceived?.Invoke(copy);
            }

            [MonoPInvokeCallback(typeof(CloseCallback))]
            private static void HandleClose(int id, int code, IntPtr reasonPtr)
            {
                if (!Active.TryGetValue(id, out WebGLWebSocketTransport? transport)) return;
                Active.Remove(id);
                transport._id = 0;
                string reason = reasonPtr == IntPtr.Zero ? string.Empty : (Marshal.PtrToStringUTF8(reasonPtr) ?? string.Empty);
                transport.RaiseClosed(StreamEnd.FromClose(code, reason));
            }
        }
#endif
    }
}
