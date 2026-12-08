using System;
using System.Globalization;

namespace WorldEngine.Cardinal
{
    /// <summary>
    /// A Q32.32 fixed-point number, as the shard's <c>fixed.Fixed</c>: <see cref="Raw"/> is the
    /// value multiplied by 2^32. The client carries it exactly and does no arithmetic on it.
    /// </summary>
    public readonly struct Fixed : IEquatable<Fixed>, IComparable<Fixed>
    {
        /// <summary>The value multiplied by 2^32.</summary>
        public readonly long Raw;

        private const double Scale = 4294967296.0;

        private Fixed(long raw)
        {
            Raw = raw;
        }

        /// <summary>The value 1.</summary>
        public static Fixed One => new Fixed(1L << 32);

        /// <summary>Returns the number whose underlying integer is <paramref name="raw"/>.</summary>
        public static Fixed FromRaw(long raw) => new Fixed(raw);

        /// <summary>
        /// Returns <paramref name="n"/> as a fixed-point number. It saturates outside
        /// [-2^31, 2^31-1], as the shard does.
        /// </summary>
        public static Fixed FromInt(long n)
        {
            if (n > int.MaxValue)
            {
                return new Fixed(long.MaxValue);
            }

            if (n < int.MinValue)
            {
                return new Fixed(long.MinValue);
            }

            return new Fixed(n << 32);
        }

        /// <summary>The nearest double. Use it to show the value, not to compute with it.</summary>
        public double ToDouble() => Raw / Scale;

        public bool Equals(Fixed other) => Raw == other.Raw;

        public override bool Equals(object? obj) => obj is Fixed other && Raw == other.Raw;

        public override int GetHashCode() => Raw.GetHashCode();

        public int CompareTo(Fixed other) => Raw.CompareTo(other.Raw);

        public static bool operator ==(Fixed a, Fixed b) => a.Raw == b.Raw;

        public static bool operator !=(Fixed a, Fixed b) => a.Raw != b.Raw;

        public override string ToString() => ToDouble().ToString("R", CultureInfo.InvariantCulture);
    }
}
