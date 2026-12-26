package webassets

import (
	"bytes"
	"strings"
	"testing"
)

func TestEmbeddedAssetsNonEmpty(t *testing.T) {
	if len(TokensCSS) == 0 {
		t.Fatal("TokensCSS is empty")
	}
	tokensStr := string(TokensCSS)
	for _, want := range []string{
		":root",
		"color-scheme: light dark;",
		"--bg: light-dark(#fafafa, #0a0b0e);",
		"--shadow-float:",
		`:root:has(> head > meta[name="color-scheme"][content="dark"])`,
		`:root:has(> head > meta[name="color-scheme"][content="light"])`,
	} {
		if !strings.Contains(tokensStr, want) {
			t.Errorf("TokensCSS missing expected marker %q", want)
		}
	}

	if len(CloudCommonJS) == 0 {
		t.Fatal("CloudCommonJS is empty")
	}
	commonStr := string(CloudCommonJS)
	for _, want := range []string{
		"DshCloudCommon",
		"dsh-cloud-color-scheme",
		"Firecracker MicroVM",
		"formatBytes",
		"formatDurationSec",
		"formatTime",
		"stateLabel",
		"driverLabel",
		"computeQuotaState",
		"computeLiveTimers",
		"buildDiagnosticsSummary",
		"formatFriendlyWakeError",
		"copyToClipboard",
		"legacyCopy",
		"downloadBlob",
		"downloadTextFile",
		"bindThemeSwitcher",
	} {
		if !strings.Contains(commonStr, want) {
			t.Errorf("CloudCommonJS missing expected marker %q", want)
		}
	}
}

func TestComposeCSS(t *testing.T) {
	if got := ComposeCSS(); len(got) != 0 {
		t.Fatalf("ComposeCSS() = %q, want empty", string(got))
	}
	if got := ComposeCSS(nil, []byte{}); len(got) != 0 {
		t.Fatalf("ComposeCSS(nil, empty) = %q, want empty", string(got))
	}

	// Single non-empty input must copy (no aliasing).
	singleIn := []byte(":root { --a: 1; }")
	singleOut := ComposeCSS(singleIn)
	if !bytes.Equal(singleOut, singleIn) {
		t.Fatalf("ComposeCSS(single) = %q, want %q", string(singleOut), string(singleIn))
	}
	singleOut[0] = 'X'
	if singleIn[0] != ':' {
		t.Fatal("ComposeCSS aliased single input slice")
	}

	// Multi-part without trailing newlines inserts \n\n.
	noNL := ComposeCSS([]byte(":root{--a:1}"), []byte("body{}"))
	if want := ":root{--a:1}\n\nbody{}"; string(noNL) != want {
		t.Fatalf("ComposeCSS(noNL) = %q, want %q", string(noNL), want)
	}

	// Multi-part with trailing newlines inserts a single blank line (\n\n total).
	withNL := ComposeCSS([]byte(":root{--a:1}\n"), []byte("body{}\n"))
	if want := ":root{--a:1}\n\nbody{}\n"; string(withNL) != want {
		t.Fatalf("ComposeCSS(withNL) = %q, want %q", string(withNL), want)
	}

	// Interleaved nil and empty slices are skipped cleanly.
	sparse := ComposeCSS(nil, []byte("a{}"), []byte{}, []byte("b{}"), nil)
	if want := "a{}\n\nb{}"; string(sparse) != want {
		t.Fatalf("ComposeCSS(sparse) = %q, want %q", string(sparse), want)
	}

	// Composing with TokensCSS must not alias TokensCSS.
	origFirst := TokensCSS[0]
	extra := []byte("body { color: var(--text); }\n")
	composed := ComposeCSS(TokensCSS, extra)
	if !bytes.HasPrefix(composed, TokensCSS) {
		t.Fatal("composed CSS does not start with TokensCSS")
	}
	if !bytes.HasSuffix(composed, extra) {
		t.Fatal("composed CSS does not end with extra CSS")
	}
	composed[0] = '!'
	if TokensCSS[0] != origFirst {
		t.Fatal("mutating composed output mutated TokensCSS")
	}
}
