package console

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	sp  = "https://sp.example.test/metadata"
	acs = "https://sp.example.test/acs?idp=1"
)

func attrs(n int) map[string]string {
	out := make(map[string]string, n)
	for i := range n {
		out[fmt.Sprint("a", i)] = "email"
	}
	return out
}

func TestConsoleValidate(t *testing.T) {
	format := ""
	require.NoError(t, Validate(sp, acs, &format, attrs(1)))
	assert.Equal(t, NameIDPersistent, format, "the default format")
	for _, f := range NameIDFormats {
		format = f
		require.NoError(t, Validate(sp, acs, &format, attrs(1)))
		assert.Equal(t, f, format)
	}
	all := map[string]string{}
	for _, s := range Sources {
		all["urn:example:"+s] = s
	}
	require.NoError(t, Validate(sp, acs, &format, all))
	require.NoError(t, Validate(strings.Repeat("ы", 1024), acs, &format, attrs(16)), "limits")
	require.NoError(t, Validate(sp, acs+strings.Repeat("x", 2048-len(acs)), &format, map[string]string{strings.Repeat("ы", 256): "groups"}), "limits")

	const badSP, badACS, badName = "sp_entity_id must be 1 to 1024 characters without control characters",
		"acs_url must be an https URL", "attribute names must be 1 to 256 characters without control characters"
	const spaceSP, spaceACS = "sp_entity_id must not start or end with white space", "acs_url must not start or end with white space"
	for name, c := range map[string]struct {
		sp, acs, format string
		attrs           map[string]string
		want            string
	}{
		"no entity id":           {"", acs, "", attrs(1), badSP},
		"long entity id":         {strings.Repeat("a", 1025), acs, "", attrs(1), badSP},
		"control in entity id":   {"a\nb", acs, "", attrs(1), badSP},
		"space before entity id": {" " + sp, acs, "", attrs(1), spaceSP},
		"space after entity id":  {sp + "\u00a0", acs, "", attrs(1), spaceSP},
		"space before acs":       {sp, " " + acs, "", attrs(1), spaceACS},
		"space after acs":        {sp, acs + " ", "", attrs(1), spaceACS},
		"no acs":                 {sp, "", "", attrs(1), badACS},
		"http acs":               {sp, "http://sp.example.test/acs", "", attrs(1), badACS},
		"acs without host":       {sp, "https:///acs", "", attrs(1), badACS},
		"acs with userinfo":      {sp, "https://u@sp.example.test/acs", "", attrs(1), badACS},
		"acs with fragment":      {sp, "https://sp.example.test/acs#f", "", attrs(1), badACS},
		"acs, an empty fragment": {sp, "https://sp.example.test/acs#", "", attrs(1), badACS},
		"long acs":               {sp, acs + strings.Repeat("x", 2049-len(acs)), "", attrs(1), badACS},
		"unknown format":         {sp, acs, "urn:x", attrs(1), "unknown name_id_format"},
		"no attributes":          {sp, acs, "", nil, "attributes: need 1 to 16"},
		"17 attributes":          {sp, acs, "", attrs(17), "attributes: need 1 to 16"},
		"empty attribute name":   {sp, acs, "", map[string]string{"": "email"}, badName},
		"long attribute name":    {sp, acs, "", map[string]string{strings.Repeat("a", 257): "email"}, badName},
		"control in a name":      {sp, acs, "", map[string]string{"a\tb": "email"}, badName},
		"unknown source":         {sp, acs, "", map[string]string{"a": "email", "b": "password"}, "unknown attribute source password"},
	} {
		assert.EqualError(t, Validate(c.sp, c.acs, &c.format, c.attrs), c.want, name)
	}
}
