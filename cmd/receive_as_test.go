package cmd

import (
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

// A bill with no secret in it is checked under the --as pubkey: key when one is
// given, so a bill addressed to that key is not refused as someone else's.
func TestCredentialForToken_UsesTheAsKey(t *testing.T) {
	cmd := &cobra.Command{}
	cmd.Flags().String("as", "pubkey:"+strings.Repeat("ab", 32), "")
	// No local identity is configured here, so a fallback to it would fail.
	t.Setenv("CASHCTL_CONFIG_DIR", t.TempDir())
	cred, err := credentialForToken(cmd, "")
	if err != nil || cred == nil {
		t.Fatalf("credentialForToken with --as = %v, %v; want the --as key", cred, err)
	}
}
