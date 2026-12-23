package main

import (
	"strings"
	"testing"
)

// The options that set tls's defaults, and what they leave. Output captured
// from Node v26.
func TestTLSOptions(t *testing.T) {
	const script = `[tls.DEFAULT_MIN_VERSION, tls.DEFAULT_MAX_VERSION, tls.DEFAULT_CIPHERS.slice(0, 22),
		crypto.constants.defaultCipherList.slice(0, 22)].join()`
	for _, c := range [][2]string{
		{"", "TLSv1.2,TLSv1.3,TLS_AES_256_GCM_SHA384,TLS_AES_256_GCM_SHA384"},
		{"--tls-min-v1.0", "TLSv1,TLSv1.3,TLS_AES_256_GCM_SHA384,TLS_AES_256_GCM_SHA384"},
		{"--tls-min-v1.1", "TLSv1.1,TLSv1.3,TLS_AES_256_GCM_SHA384,TLS_AES_256_GCM_SHA384"},
		{"--tls-min-v1.2", "TLSv1.2,TLSv1.3,TLS_AES_256_GCM_SHA384,TLS_AES_256_GCM_SHA384"},
		{"--tls-min-v1.3", "TLSv1.3,TLSv1.3,TLS_AES_256_GCM_SHA384,TLS_AES_256_GCM_SHA384"},
		{"--tls-max-v1.2", "TLSv1.2,TLSv1.2,TLS_AES_256_GCM_SHA384,TLS_AES_256_GCM_SHA384"},
		{"--tls-max-v1.3", "TLSv1.2,TLSv1.3,TLS_AES_256_GCM_SHA384,TLS_AES_256_GCM_SHA384"},
		{"--tls-min-v1.0 --tls-min-v1.3", "TLSv1,TLSv1.3,TLS_AES_256_GCM_SHA384,TLS_AES_256_GCM_SHA384"},
		{"--tls-max-v1.2 --tls-max-v1.3", "TLSv1.2,TLSv1.3,TLS_AES_256_GCM_SHA384,TLS_AES_256_GCM_SHA384"},
		{"--tls-cipher-list=AES128-SHA", "TLSv1.2,TLSv1.3,AES128-SHA,AES128-SHA"},
		{"--tls-cipher-list AES128-SHA", "TLSv1.2,TLSv1.3,AES128-SHA,AES128-SHA"},
	} {
		out, code := runCLI(t, append(strings.Fields(c[0]), "-p", script)...)
		if strings.TrimSpace(out) != c[1] || code != 0 {
			t.Errorf("%s: got %q (status %d), want %q", c[0], out, code, c[1])
		}
	}
}

func TestConflictingOptions(t *testing.T) {
	for _, c := range [][2]string{
		{"--tls-min-v1.3 --tls-max-v1.2", "either --tls-min-v1.3 or --tls-max-v1.2 can be used, not both"},
		{"--use-openssl-ca --use-system-ca", "either --use-openssl-ca or --use-system-ca can be used, not both"},
		{"--use-openssl-ca --use-bundled-ca", "either --use-openssl-ca or --use-bundled-ca can be used, not both"},
		{"--tls-min-v1.3 --tls-max-v1.3", ""},
	} {
		if got := conflictingOptions(strings.Fields(c[0])); got != c[1] {
			t.Errorf("%s: got %q, want %q", c[0], got, c[1])
		}
	}
}
