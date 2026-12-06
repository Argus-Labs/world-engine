package golden

// BeforeKeepsSequenceSpace makes the client one from before ClientHello.keeps_sequence_space, for
// the tests of this package: its hello does not set the field. The corpus holds no such client,
// because a client of today cannot play one.
func (c *Client) BeforeKeepsSequenceSpace() {
	c.keeps = false
}
