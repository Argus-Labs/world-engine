package wiregen

// GenerateNoCompile runs generation without invoking the final go compile check. Used in tests
// for //world:game Definition(...) output while world/server is ported in a later wave.
func GenerateNoCompile(opts Options) (*Result, error) {
	return generate(opts, false)
}
