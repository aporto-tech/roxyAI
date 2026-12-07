package helps

import (
	"strings"
	"testing"

	"github.com/MoeForge/moego/json"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDevinJSONControlsPreserveDecodedContent(t *testing.T) {
	var controls strings.Builder
	for c := byte(0); c < 0x20; c++ {
		controls.WriteByte(c)
	}
	value := "雪" + controls.String() + "quoted\" and slash\\end"
	encoded, err := json.Marshal(value)
	require.NoError(t, err)
	raw := "\"雪" + controls.String() + `quoted\" and slash\\end"`
	for split := 0; split <= len(raw); split++ {
		n := &DevinJSONControlNormalizer{}
		a, err := n.Feed(raw[:split])
		require.NoError(t, err)
		b, err := n.Feed(raw[split:])
		require.NoError(t, err)
		assert.Equal(t, string(encoded), a+b, "split %d", split)
		var decoded string
		require.NoError(t, json.Unmarshal([]byte(a+b), &decoded))
		assert.Equal(t, value, decoded)
		assert.Equal(t, 32, n.controls)
	}
}

func TestDevinJSONControlsLeaveOtherBytesUntouched(t *testing.T) {
	for _, raw := range []string{
		` {"s":"escaped\n\u0000\\\"雪"} `,
		"\x00{\"s\":\"x\"}\x01",
		"{\"s\":\"x\\\ny\"}",
		`{"s":"x\q"}`,
		`{"s":"\uD800"}`,
		"```json\r\n{\"s\":\"ok\"}\r\n```",
	} {
		for split := 0; split <= len(raw); split++ {
			n := &DevinJSONControlNormalizer{}
			a, err := n.Feed(raw[:split])
			require.NoError(t, err)
			b, err := n.Feed(raw[split:])
			require.NoError(t, err)
			assert.Equal(t, raw, a+b)
			assert.False(t, n.Changed())
		}
	}
}

func TestDevinJSONControlsBoundNormalizedSize(t *testing.T) {
	n := &DevinJSONControlNormalizer{}
	raw := `"` + strings.Repeat("\x00", (devinJSONLimit-2)/6) + `"  `
	normalized, err := n.Feed(raw)
	require.NoError(t, err)
	require.Len(t, normalized, devinJSONLimit)
	_, err = n.Feed(" ")
	require.Error(t, err)
	n = &DevinJSONControlNormalizer{}
	_, err = n.Feed(`"` + strings.Repeat("\x00", devinJSONLimit/6+1) + `"`)
	require.Error(t, err, "raw bytes fit but normalized bytes must obey the same cap")
	n = &DevinJSONControlNormalizer{}
	spaces := strings.Repeat(" ", devinJSONLimit+1)
	unchanged, err := n.Feed(spaces)
	require.NoError(t, err, "unchanged tool-only whitespace remains subject to the original validator")
	require.Equal(t, spaces, unchanged)
}
