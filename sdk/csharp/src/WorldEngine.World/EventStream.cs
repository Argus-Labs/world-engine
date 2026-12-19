using System;

namespace WorldEngine.World
{
    internal interface IEventDispatcher
    {
        ITypeDescriptor Descriptor { get; }
        void Dispatch(ReadOnlySpan<byte> payload, ulong tick, Action<Exception>? onError);
    }

    /// <summary>
    /// Typed stream of server-emitted events of type <typeparamref name="T"/>.
    /// Payloads are decoded directly from the frame's <see cref="ReadOnlySpan{T}"/> without
    /// copying into a per-event byte array, and skipped completely when no handler is subscribed.
    /// </summary>
    public sealed class EventStream<T> : IEventDispatcher
    {
        private readonly EventType<T> _type;

        internal EventStream(EventType<T> type)
        {
            _type = type;
        }

        public EventType<T> Type => _type;
        ITypeDescriptor IEventDispatcher.Descriptor => _type;

        /// <summary>Raised in exact server emission order with the decoded event and tick number.</summary>
        public event Action<T, ulong>? Received;

        void IEventDispatcher.Dispatch(ReadOnlySpan<byte> payload, ulong tick, Action<Exception>? onError)
        {
            Action<T, ulong>? handlers = Received;
            if (handlers == null)
            {
                return;
            }

            var reader = new MsgPackReader(payload);
            T value = _type.ReadValue(ref reader);
            try
            {
                handlers(value, tick);
            }
            catch (Exception ex)
            {
                onError?.Invoke(ex);
            }
        }
    }
}
