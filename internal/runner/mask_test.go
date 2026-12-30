package runner

import (
	"strings"
	"testing"
)

func TestStreamingSecretMasking(t *testing.T) {
	t.Parallel()

	secrets := map[string]string{
		"API_KEY": "SUPER_SECRET_TOKEN_9876",
		"PEM_KEY": "-----BEGIN PRIVATE KEY-----\nMIIEvQIBADANBgkqhkiG9w0BAQEF\nSECOND_SECRET_LINE_XYZ\n-----END PRIVATE KEY-----\n",
	}
	masks := buildMaskPatterns(secrets)

	streamAll := func(chunks []string) string {
		var out strings.Builder
		tail := ""
		for _, ch := range chunks {
			emit, keep := maskStreaming(tail+ch, masks, false)
			out.WriteString(emit)
			tail = keep
		}
		emit, _ := maskStreaming(tail, masks, true)
		out.WriteString(emit)
		return out.String()
	}

	// 1. Secret split directly across two flush boundaries.
	got := streamAll([]string{"token=SUPER_SEC", "RET_TOKEN_9876 ok\n"})
	if got != "token=*** ok\n" {
		t.Errorf("split secret: got %q, want %q", got, "token=*** ok\n")
	}

	// 2. Secret streamed 1 byte at a time must never leak.
	msg := "prefix SUPER_SECRET_TOKEN_9876 suffix"
	oneByte := make([]string, len(msg))
	for i := range msg {
		oneByte[i] = msg[i : i+1]
	}
	if got := streamAll(oneByte); got != "prefix *** suffix" {
		t.Errorf("byte-by-byte secret: got %q, want %q", got, "prefix *** suffix")
	}

	// 3. Multi-line secret printed with CRLF or individual lines must be masked.
	got = streamAll([]string{
		"key:\r\nMIIEvQIBADAN", "BgkqhkiG9w0BAQEF\r\n",
		"and line: SECOND_SECRET_", "LINE_XYZ!\n",
	})
	for _, leak := range []string{"MIIEvQIBADAN", "BgkqhkiG9w0BAQEF", "SECOND_SECRET", "LINE_XYZ"} {
		if strings.Contains(got, leak) {
			t.Errorf("multi-line secret leaked %q in %q", leak, got)
		}
	}

	// 4. Normal log line that doesn't end with a secret prefix streams immediately (no tail held).
	emit, keep := maskStreaming("normal log line\n", masks, false)
	if emit != "normal log line\n" || keep != "" {
		t.Errorf("normal line held tail: emit=%q keep=%q", emit, keep)
	}
}
