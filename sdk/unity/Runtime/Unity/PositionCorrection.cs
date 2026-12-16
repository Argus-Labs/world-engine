using UnityEngine;

namespace WorldEngine.World.Unity
{
    /// <summary>Ease a correction visually while physics immediately uses the reconciled pose.</summary>
    public struct PositionCorrection
    {
        public Vector3 Offset { get; private set; }

        /// <summary>Preserve the previous visual position, up to a maximum error distance.</summary>
        public void Preserve(Vector3 before, Vector3 corrected, float maxDistance = float.PositiveInfinity) =>
            Offset = Vector3.ClampMagnitude(before - corrected, Mathf.Max(0, maxDistance));

        /// <summary>Call once per render with a fresh position. Neither simulation pose is modified.</summary>
        public Vector3 Apply(Vector3 position, float deltaSeconds, float halfLife = .06f)
        {
            Offset *= halfLife > 0 ? Mathf.Pow(.5f, Mathf.Max(0, deltaSeconds) / halfLife) : 0;
            return position + Offset;
        }

        public void Clear() => Offset = Vector3.zero;
    }
}
