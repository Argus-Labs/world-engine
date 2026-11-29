package printer

import (
	"io"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/guumaster/logsymbols"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var ansiPattern = regexp.MustCompile(`\x1b\[[0-9;]*[a-zA-Z]`)

func stripANSI(s string) string {
	return ansiPattern.ReplaceAllString(s, "")
}

func captureStdout(t *testing.T, fn func()) string {
	t.Helper()

	orig := os.Stdout
	r, w, err := os.Pipe()
	require.NoError(t, err)

	os.Stdout = w //nolint:reassign // capturing stdout in tests

	fn()

	_ = w.Close()
	os.Stdout = orig //nolint:reassign // restore stdout
	buf, _ := io.ReadAll(r)
	_ = r.Close()

	return string(buf)
}

func TestSuccessf(t *testing.T) {
	out := captureStdout(t, func() { Successf("num=%d", 7) })
	assert.Contains(t, out, "num=7")

	out = captureStdout(t, func() { Successf("msg-with-nl\n") })
	assert.Contains(t, out, "msg-with-nl")
	assert.True(t, strings.HasSuffix(out, "\n"))
}

func TestErrorVariants(t *testing.T) {
	out := captureStdout(t, func() { Errorln("errln") })
	assert.Contains(t, out, "errln")
	assert.True(t, strings.HasSuffix(out, "\n"))

	out = captureStdout(t, func() { Errorf("e=%s", "X") })
	assert.Contains(t, out, "e=X")
}

// Later lines sit under the first, with no trailing padding (it wraps into
// blank rows on a narrow terminal).
func TestErrorMultiline(t *testing.T) {
	want := string(logsymbols.Error) + " first\n  second line\n"
	assert.Equal(t, want, stripANSI(captureStdout(t, func() { Errorln("first\nsecond line") })))
	assert.Equal(t, want, stripANSI(captureStdout(t, func() { Errorf("first\n%s\n", "second line") })))
}

func TestInfoVariants(t *testing.T) {
	out := captureStdout(t, func() { Infoln("infoln") })
	assert.Contains(t, out, "infoln")
	assert.True(t, strings.HasSuffix(out, "\n"))

	out = captureStdout(t, func() { Infof("i=%d", 3) })
	assert.Contains(t, out, "i=3")
}

func TestNotificationVariants(t *testing.T) {
	out := captureStdout(t, func() { Notificationln("noteln") })
	assert.Contains(t, out, "noteln")
	assert.True(t, strings.HasSuffix(out, "\n"))

	out = captureStdout(t, func() { Notificationf("n=%d", 5) })
	assert.Contains(t, out, "n=5")
}

func TestNewLine(t *testing.T) {
	out := captureStdout(t, func() { NewLine(0) })
	assert.Empty(t, out)

	out = captureStdout(t, func() { NewLine(3) })
	assert.Equal(t, "\n\n\n", out)
}
