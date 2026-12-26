package state

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseTFVarsStringList(t *testing.T) {
	lan := "192.168.1.0/24"
	ts := "100.64.0.0/10"
	both := []string{lan, ts}

	for name, tc := range map[string]struct {
		content string
		want    []string
	}{
		"one line":             {`key = ["192.168.1.0/24", "100.64.0.0/10"]`, both},
		"multi-line":           {"key = [\n  \"192.168.1.0/24\",\n  \"100.64.0.0/10\",\n]\n", both},
		"CRLF":                 {"key = [\r\n  \"192.168.1.0/24\",\r\n  \"100.64.0.0/10\"\r\n]\r\n", both},
		"bracket on next line": {"key =\n[\"192.168.1.0/24\", \"100.64.0.0/10\"]", both},
		"trailing comments":    {"key = [ # sources\n  \"192.168.1.0/24\", // lan\n  \"100.64.0.0/10\" # tailnet\n] # end\n", both},
		"empty":                {`key = []`, nil},
		"absent":               {`other = ["192.168.1.0/24"]`, nil},
		"unterminated":         {`key = ["192.168.1.0/24"`, nil},
		"commented key":        {`# key = ["192.168.1.0/24"]`, nil},
		"markers in quotes":    {`key = ["a#b", "c//d", "e/*f", "g]h"]`, []string{"a#b", "c//d", "e/*f", "g]h"}},

		"hash-commented entry":  {"key = [\n  \"192.168.1.0/24\",\n  # \"0.0.0.0/0\",\n  \"100.64.0.0/10\",\n]\n", both},
		"slash-commented entry": {"key = [\n  \"192.168.1.0/24\",\n  // \"0.0.0.0/0\",\n  \"100.64.0.0/10\",\n]\n", both},
		"block-commented entry": {"key = [\n  \"192.168.1.0/24\",\n  /* \"0.0.0.0/0\",\n  */ \"100.64.0.0/10\",\n]\n", both},
		"bracket in comment":    {"key = [\n  \"192.168.1.0/24\", # was [a]\n  \"100.64.0.0/10\",\n]\n", both},
		"everything commented":  {"key = [\n  # \"0.0.0.0/0\",\n]\n", nil},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, parseTFVarsStringList(tc.content, "key"))
		})
	}
}

func TestParseTFVarsStringList_ExampleFile(t *testing.T) {
	content, err := os.ReadFile("../../../terraform/terraform.tfvars.example")
	require.NoError(t, err)
	assert.Nil(t, parseTFVarsStringList(string(content), "admin_allowed_cidrs"))
}
