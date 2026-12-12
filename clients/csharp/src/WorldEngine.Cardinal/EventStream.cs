using System;

namespace WorldEngine.Cardinal
{
    /// <summary>Hears about every event a session receives, as the bytes that carried it.</summary>
    public delegate void EventObserver(SchemaType type, ReadOnlySpan<byte> payload);

    /// <summary>The events of one type that a session receives, without their type.</summary>
    public abstract class EventStream
    {
        private protected EventStream(SchemaType type)
        {
            Type = type;
        }

        /// <summary>The event's type.</summary>
        public SchemaType Type { get; }

        internal abstract void Dispatch(ReadOnlySpan<byte> payload);
    }

    /// <summary>
    /// The events of type <typeparamref name="T"/> that a session receives. A generated API class
    /// exposes each as a C# event; this is what stands behind it. An event nobody listens to is not
    /// decoded.
    /// </summary>
    public sealed class EventStream<T> : EventStream
        where T : struct
    {
        private readonly EventType<T> _type;
        private Action<T>? _handlers;

        internal EventStream(EventType<T> type)
            : base(type)
        {
            _type = type;
        }

        public void Subscribe(Action<T>? handler) => _handlers += handler;

        public void Unsubscribe(Action<T>? handler) => _handlers -= handler;

        internal override void Dispatch(ReadOnlySpan<byte> payload)
        {
            Action<T>? handlers = _handlers;
            if (handlers == null)
            {
                return;
            }

            var reader = new WireReader(payload);
            handlers(_type.Read(ref reader));
        }
    }
}
