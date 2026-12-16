package jsengine

import (
	"strings"
	"unicode/utf8"

	"golang.org/x/text/encoding"
	"golang.org/x/text/encoding/charmap"
	"golang.org/x/text/encoding/htmlindex"
)

// SourceText returns script source as UTF-8, which goja requires. Valid UTF-8
// is returned unchanged; anything else is decoded from charset (a WHATWG
// label), or from windows-1252 when charset is empty or unknown. If decoding
// fails, invalid bytes are replaced with U+FFFD.
func SourceText(source, charset string) string {
	if utf8.ValidString(source) {
		return source
	}
	var enc encoding.Encoding = charmap.Windows1252
	if charset != "" {
		if labelled, err := htmlindex.Get(charset); err == nil {
			enc = labelled
		}
	}
	if decoded, err := enc.NewDecoder().String(source); err == nil && utf8.ValidString(decoded) {
		return decoded
	}
	return strings.ToValidUTF8(source, "�")
}
