package webassets

import (
	"bytes"
	_ "embed"
)

// TokensCSS holds the canonical shared CSS design tokens and color-scheme rules
// composed into /auth/assets/auth.css and /admin/assets/css/tokens.css.
//
//go:embed assets/tokens.css
var TokensCSS []byte

// CloudCommonJS holds the shared dual-mode (UMD/CJS + browser global) helper
// library used by the gateway workspace shell and portal account UI.
//
//go:embed assets/cloud-common.js
var CloudCommonJS []byte

// WorkspaceFilesUIJS holds the shared CSP-safe workspace file manager UI widget
// embedded into both the standalone /files page and the workspace shell drawer.
//
//go:embed assets/workspace-files-ui.js
var WorkspaceFilesUIJS []byte

// ComposeCSS concatenates non-empty CSS byte slices into a newly allocated slice,
// separated by a blank line so adjacent stylesheets never merge rules.
// The returned slice never aliases any input slice.
func ComposeCSS(parts ...[]byte) []byte {
	var total int
	for _, p := range parts {
		total += len(p) + 2
	}
	var buf bytes.Buffer
	buf.Grow(total)
	for _, p := range parts {
		if len(p) == 0 {
			continue
		}
		if buf.Len() > 0 {
			b := buf.Bytes()
			if b[len(b)-1] != '\n' {
				buf.WriteByte('\n')
			}
			buf.WriteByte('\n')
		}
		buf.Write(p)
	}
	if buf.Len() == 0 {
		return []byte{}
	}
	return buf.Bytes()
}
