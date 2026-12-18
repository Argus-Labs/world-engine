package intershard

// DefaultMaxPayload is the largest message a NATS server takes unless its max_payload says
// otherwise. Pass it to [MaxMessageBytes] when configuring [world.OutboxLimits.MessageBytes].
const DefaultMaxPayload = 1 << 20

// EnvelopeOverhead is the worst-case byte budget reserved for the inter-shard envelope fields and
// the NATS Nats-Msg-Id header block (covering addresses up to 64 bytes, wire type names up to 128
// bytes, and 20-digit decimal history, epoch, and tick numbers).
const EnvelopeOverhead = 512

// MaxMessageBytes returns the largest encoded payload size ([world.OutboxLimits.MessageBytes])
// that fits inside a NATS broker with the given maxPayload after accounting for
// [EnvelopeOverhead]. It returns 0 when maxPayload does not exceed [EnvelopeOverhead].
func MaxMessageBytes(maxPayload int) int {
	if maxPayload <= EnvelopeOverhead {
		return 0
	}

	return maxPayload - EnvelopeOverhead
}
