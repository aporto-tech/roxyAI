package helps

import (
	"bufio"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"io"
	"iter"
	"net/http"
	"strings"
	"unicode"

	"github.com/MoeForge/moego/json"
)

// DevinJSONPrefixGuard feeds the same streaming JSON parser used by the final
// validator. The reader yields only when it needs another content fragment:
// temporary lack of input is never presented to the parser as end-of-file.
type DevinJSONPrefixGuard struct {
	contract       *DevinStructuredOutput
	verifiedRoot   json.RawMessage
	schemaMismatch bool
	chunk          string
	more           func(struct{}) bool
	next           func() (struct{}, bool)
	stop           func()
	syntax         string
	offset         int64
}

// A deployment may bind the guard to a single gateway channel through its
// server-injected marker. The binary contains only the lowercase digest.
var devinJSONPrefixGuardDigest string

// DevinFlashGuardMatches verifies the gateway's existing channel marker.
func DevinFlashGuardMatches(h http.Header) bool {
	return devinGuardStatus(h, devinJSONPrefixGuardDigest) == "matched"
}

// Only return fixed labels. Neither the marker nor its digest belongs in logs.
func devinGuardStatus(h http.Header, digest string) string {
	if digest == "" {
		return "unconfigured"
	}
	if len(digest) != 2*sha256.Size {
		return "invalid_digest"
	}
	values := h.Values("X-Aporto-Flash-JSON-Guard")
	if len(values) == 0 {
		return "missing_header"
	}
	if len(values) != 1 || len(values[0]) == 0 || len(values[0]) > 256 {
		return "invalid_header"
	}
	sum := sha256.Sum256([]byte(values[0]))
	if subtle.ConstantTimeCompare([]byte(hex.EncodeToString(sum[:])), []byte(digest)) != 1 {
		return "mismatch"
	}
	return "matched"
}

func (s *DevinStructuredOutput) NewJSONPrefixGuard(h http.Header) *DevinJSONPrefixGuard {
	if s == nil || !s.allowJSONFence || !DevinFlashGuardMatches(h) {
		return nil
	}
	g := &DevinJSONPrefixGuard{contract: s}
	g.next, g.stop = iter.Pull(func(yield func(struct{}) bool) {
		g.more = yield
		g.scan()
	})
	return g
}

func (g *DevinJSONPrefixGuard) Close() {
	if g != nil {
		g.stop()
	}
}

func (g *DevinJSONPrefixGuard) Feed(content string) bool {
	if g == nil || content == "" {
		return false
	}
	g.chunk = content
	g.next()
	return g.syntax != "" || g.schemaMismatch
}

// Rejection reports only a fixed public reason for a decisive content frame.
func (g *DevinJSONPrefixGuard) Rejection() DevinStructuredOutputError {
	if g.schemaMismatch {
		return DevinStructuredOutputError{Output: true, Reason: devinSchemaMismatchReason}
	}
	return DevinStructuredOutputError{Output: true, Reason: devinInvalidJSONReason}
}

func (g *DevinJSONPrefixGuard) Read(dst []byte) (int, error) {
	for len(g.chunk) == 0 {
		if !g.more(struct{}{}) {
			return 0, io.EOF
		}
	}
	n := copy(dst, g.chunk)
	g.chunk = g.chunk[n:]
	return n, nil
}

func devinJSONWhitespace(c rune) bool {
	return c == ' ' || c == '\t' || c == '\r' || c == '\n'
}

func (g *DevinJSONPrefixGuard) scan() {
	reader := bufio.NewReader(g)
	var before int64
	wrapped := false
	toolWhitespaceOnly := false
	for {
		r, size, err := reader.ReadRune()
		if err != nil {
			return
		}
		if unicode.IsSpace(r) {
			// A tool-only turn may contain Unicode whitespace even when it
			// isn't JSON whitespace. Keep waiting for a non-space character.
			toolWhitespaceOnly = toolWhitespaceOnly || !devinJSONWhitespace(r)
			before += int64(size)
			continue
		}
		if toolWhitespaceOnly {
			g.syntax, g.offset = "invalid_value", before+1
			return
		}
		if r != '`' {
			_ = reader.UnreadRune()
			break
		}
		wrapped = true
		header := "`"
		count := 1
		padded := false
		before += int64(size)
		for {
			c, n, errRead := reader.ReadRune()
			if errRead != nil {
				return
			}
			before += int64(n)
			headerOK := header == "```" || strings.EqualFold(header, "```json")
			if c == '\n' && headerOK {
				break
			}
			if (c == '\t' || c == ' ' || c == '\r') && headerOK {
				padded = true
				continue
			}
			count++
			header += string(c)
			const full = "```json"
			if padded || count > len(full) || !strings.EqualFold(header, full[:count]) {
				g.syntax, g.offset = "invalid_fence", before
				return
			}
		}
		break
	}

	decoder := json.NewDecoder(reader)
	var raw json.RawMessage
	if err := decoder.Decode(&raw); err != nil {
		var syntax *json.SyntaxError
		if errors.As(err, &syntax) {
			g.syntax, g.offset = devinJSONSyntaxClass(syntax.Error()), before+syntax.Offset
		}
		return
	}
	// A closed object or array cannot acquire another member in a later
	// append-only content frame. Scalars retain their original EOS behavior.
	if len(raw) > 0 && (raw[0] == '{' || raw[0] == '[') {
		value, err := parseDevinBoundedJSON(raw, devinJSONLimit)
		if err == nil {
			if g.contract.schema.Validate(value) != nil {
				g.schemaMismatch = true
				g.offset = before + decoder.InputOffset()
				return
			}
			g.verifiedRoot = raw
		}
		// Ambiguous or over-limit JSON keeps the canonical terminal classification.
	}
	// Preserve the bytes the decoder read past the first value. In a fenced
	// answer only a closing fence at the start of a line can follow it.
	tail := bufio.NewReader(io.MultiReader(decoder.Buffered(), reader))
	offset := before + decoder.InputOffset()
	ticks := 0
	newline := false
	for {
		c, err := tail.ReadByte()
		if err != nil {
			return
		}
		offset++
		if devinJSONWhitespace(rune(c)) && (ticks == 0 || ticks == 3) {
			newline = c == '\n'
			continue
		}
		if wrapped && c == '`' && (ticks == 0 && newline || ticks == 1 || ticks == 2) {
			ticks++
			continue
		}
		g.syntax, g.offset = "trailing_data", offset
		return
	}
}

func devinJSONSyntaxClass(message string) string {
	// The complete parser message remains in memory; only fixed categories escape.
	for _, entry := range []struct{ needle, category string }{
		{"in string escape code", "invalid_escape"},
		{"invalid escape sequence", "invalid_escape"},
		{"in \\u hexadecimal character escape", "invalid_unicode_escape"},
		{"after object key:value pair", "missing_comma_or_close"},
		{"after array element", "missing_comma_or_close"},
		{"after object key", "missing_colon"},
		{"looking for beginning of object key string", "invalid_key"},
		{"looking for beginning of value", "invalid_value"},
		{"in string literal", "invalid_string"},
		{" in string", "invalid_string"},
		{"in numeric literal", "invalid_number"},
		{"in exponent of numeric literal", "invalid_number"},
	} {
		if strings.Contains(message, entry.needle) {
			return entry.category
		}
	}
	return "unknown"
}
