package redact

import (
	"bytes"
	"io"
	"strings"
	"testing"
)

func TestStringMasksCredentials(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"pairs", `password="one two" api_key=sample; {"access_token":"three four"}`,
			`password=[REDACTED] api_key=[REDACTED] {"access_token":[REDACTED]}`},
		{"unquoted comma", "password=first,second ready", "password=[REDACTED] ready"},
		{"unquoted semicolon", "password=first;second ready", "password=[REDACTED] ready"},
		{"unquoted ampersand", "password=first&second ready", "password=[REDACTED] ready"},
		{"flag", `--password 'one two' --mode check`, `--password [REDACTED] --mode check`},
		{"url", "download https://member:p%40ss@example.com/data?a=first&a=second&b=has%26separator&c=first@second",
			"download https://[REDACTED]@example.com/data?a=[REDACTED]&a=[REDACTED]&b=[REDACTED]&c=[REDACTED]"},
		{"url sensitive query key", "https://example.com/data?a=first;token=second&b=third ready",
			"https://example.com/data?a=[REDACTED];token=[REDACTED] ready"},
		{"url question mark in userinfo", "download https://user:p?assword@example.com/x ready",
			"download https://[REDACTED] ready"},
		{"url at sign in query", "download https://example.com?token=first@second ready",
			"download https://[REDACTED] ready"},
		{"auth", "aUtHoRiZaTiOn: Basic payload\r\n continued\nready",
			"aUtHoRiZaTiOn: [REDACTED]\r\n[REDACTED]\nready"},
		{"token", "token " + "gh" + "p_" + strings.Repeat("Q", 36), "token [REDACTED]"},
		{"tailscale", "token " + "tskey" + "-auth-" + strings.Repeat("Q", 22), "token [REDACTED]"},
		{"jwt", "token " + "ey" + "Jfixture.sample.sig", "token [REDACTED]"},
		{"pem", "ready\n-----BEGIN " + "PRIVATE KEY-----\nbody\n-----END CERTIFICATE-----\nmore\n-----END " + "PRIVATE KEY-----\ndone",
			"ready\n[REDACTED]\n[REDACTED]\n[REDACTED]\n[REDACTED]\n[REDACTED]\ndone"},
		{"unterminated", "-----BEGIN " + "OPENSSH PRIVATE KEY-----\nbody", "[REDACTED]\n[REDACTED]"},
		{"ordinary", "starting check\r\ncompleted", "starting check\r\ncompleted"},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			if got := String(tt.in); got != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestWriterHoldsIncompleteLinesAndBoundsMemory(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	w := NewWriter(&out)
	for _, part := range []string{"pass", "word=sec", "ret\nready", "\npasswd=more"} {
		if _, err := io.WriteString(w, part); err != nil {
			t.Fatal(err)
		}
	}
	if got := out.String(); got != "password=[REDACTED]\nready\n" {
		t.Fatalf("output before close: %q", got)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); got != "password=[REDACTED]\nready\npasswd=[REDACTED]" {
		t.Fatalf("output after close: %q", got)
	}
	if got := String(strings.Repeat("x", maxLine+1) + "\nbody"); got != mask+"\n" {
		t.Fatalf("oversized input wrote %d bytes", len(got))
	}
}
