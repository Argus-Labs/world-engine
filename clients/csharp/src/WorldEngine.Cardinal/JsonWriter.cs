using System;
using System.Globalization;
using System.Text;

namespace WorldEngine.Cardinal
{
    /// <summary>
    /// Writes the canonical JSON form of state and messages: the form the golden corpus holds and
    /// the Go side writes byte for byte. It is for tests, tools and bug reports, not for a wire.
    /// </summary>
    /// <remarks>
    /// The rules, which make the text exact and the same in every language:
    /// <list type="bullet">
    /// <item>No white space. Members are in the order they are written.</item>
    /// <item>32-bit integers and bools are JSON numbers and bools.</item>
    /// <item>64-bit integers, entities and fixed-point numbers (by their raw integer) are decimal
    /// strings.</item>
    /// <item>A float is the string <c>f32:</c> or <c>f64:</c> followed by its bits in hex, so NaN,
    /// negative zero and every other value survive.</item>
    /// <item>Bytes are a lower-case hex string.</item>
    /// <item>A string escapes only the quote, the backslash and the characters below U+0020.</item>
    /// </list>
    /// </remarks>
    public sealed class JsonWriter
    {
        private const string Hex = "0123456789abcdef";

        private readonly StringBuilder _text = new StringBuilder();
        private bool[] _used = new bool[16];
        private int _depth;
        private bool _afterName;

        /// <summary>Forgets what was written.</summary>
        public void Reset()
        {
            _text.Clear();
            _depth = 0;
            _afterName = false;
            _used[0] = false;
        }

        public override string ToString() => _text.ToString();

        private void Separate()
        {
            if (_afterName)
            {
                _afterName = false;
                return;
            }

            if (_used[_depth])
            {
                _text.Append(',');
            }

            _used[_depth] = true;
        }

        private void Open(char bracket)
        {
            Separate();
            _text.Append(bracket);
            _depth++;
            if (_depth == _used.Length)
            {
                Array.Resize(ref _used, _used.Length * 2);
            }

            _used[_depth] = false;
        }

        private void Close(char bracket)
        {
            _depth--;
            _text.Append(bracket);
        }

        public void BeginObject() => Open('{');

        public void EndObject() => Close('}');

        public void BeginArray() => Open('[');

        public void EndArray() => Close(']');

        /// <summary>Writes the name of the next member of an object.</summary>
        public void Name(string name)
        {
            Separate();
            Quote(name);
            _text.Append(':');
            _afterName = true;
        }

        public void Name(int key) => Name(key.ToString(CultureInfo.InvariantCulture));

        public void Name(long key) => Name(key.ToString(CultureInfo.InvariantCulture));

        public void Name(uint key) => Name(key.ToString(CultureInfo.InvariantCulture));

        public void Name(ulong key) => Name(key.ToString(CultureInfo.InvariantCulture));

        public void Name(Entity key) => Name(key.Value);

        public void Name(Fixed key) => Name(key.Raw);

        public void Value(bool value)
        {
            Separate();
            _text.Append(value ? "true" : "false");
        }

        public void Value(int value)
        {
            Separate();
            _text.Append(value.ToString(CultureInfo.InvariantCulture));
        }

        public void Value(uint value)
        {
            Separate();
            _text.Append(value.ToString(CultureInfo.InvariantCulture));
        }

        public void Value(long value)
        {
            Separate();
            _text.Append('"').Append(value.ToString(CultureInfo.InvariantCulture)).Append('"');
        }

        public void Value(ulong value)
        {
            Separate();
            _text.Append('"').Append(value.ToString(CultureInfo.InvariantCulture)).Append('"');
        }

        public void Value(float value)
        {
            Separate();
            _text.Append("\"f32:");
            HexDigits(unchecked((uint)BitConverter.SingleToInt32Bits(value)), 8);
            _text.Append('"');
        }

        public void Value(double value)
        {
            Separate();
            _text.Append("\"f64:");
            HexDigits(unchecked((ulong)BitConverter.DoubleToInt64Bits(value)), 16);
            _text.Append('"');
        }

        public void Value(Entity value) => Value(value.Value);

        public void Value(Fixed value) => Value(value.Raw);

        public void Value(string? value)
        {
            Separate();
            Quote(value ?? "");
        }

        /// <summary>Writes bytes as a lower-case hex string.</summary>
        public void Bytes(ReadOnlySpan<byte> value)
        {
            Separate();
            _text.Append('"');
            for (int i = 0; i < value.Length; i++)
            {
                _text.Append(Hex[value[i] >> 4]).Append(Hex[value[i] & 0xF]);
            }

            _text.Append('"');
        }

        /// <summary>Writes text that is already JSON as the next value.</summary>
        public void Raw(string json)
        {
            Separate();
            _text.Append(json);
        }

        private void HexDigits(ulong value, int digits)
        {
            for (int shift = (digits - 1) * 4; shift >= 0; shift -= 4)
            {
                _text.Append(Hex[(int)((value >> shift) & 0xF)]);
            }
        }

        private void Quote(string value)
        {
            _text.Append('"');
            for (int i = 0; i < value.Length; i++)
            {
                char c = value[i];
                if (c == '"' || c == '\\')
                {
                    _text.Append('\\').Append(c);
                }
                else if (c < 0x20)
                {
                    _text.Append("\\u00").Append(Hex[c >> 4]).Append(Hex[c & 0xF]);
                }
                else
                {
                    _text.Append(c);
                }
            }

            _text.Append('"');
        }
    }
}
