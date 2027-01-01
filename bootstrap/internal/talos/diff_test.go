package talos

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

const dryRunDetails = `Dry run summary:
Applied configuration without a reboot (skipped in dry-run).
Config diff:

--- a
+++ b
@@ -3,12 +3,12 @@
 machine:
     token: s3cret.machinetoken
     ca:
         crt: LS0tLS1CRUdJTg==
-        key: LS0tLS1PTERLRVk=
+        key: LS0tLS1ORVdLRVk=
     kubelet:
-        image: ghcr.io/siderolabs/kubelet:v1.36.0
+        image: ghcr.io/siderolabs/kubelet:v1.37.1
     files:
         - content: |
             password=s3cretpassword
             aGVsbG8gc2VjcmV0
+        - https://user:s3cretpw@registry.example
--- s3cretremoved
@@ -40,2 +40,2 @@
-    secretboxEncryptionSecret: s3cretbox
+    allowSchedulingOnControlPlanes: false
`

func TestRedactedDiff(t *testing.T) {
	diff := redactedDiff(dryRunDetails)

	for _, secret := range []string{"s3cret", "LS0t", "aGVs", "password=", "user:"} {
		assert.NotContains(t, diff, secret)
	}
	for _, shown := range []string{
		"@@ -3,12 +3,12 @@",
		"-        key: <hidden>\n+        key: <hidden>",
		"-        image: ghcr.io/siderolabs/kubelet:v1.36.0\n+        image: ghcr.io/siderolabs/kubelet:v1.37.1",
		"+        - <hidden>",
		"+    allowSchedulingOnControlPlanes: false",
	} {
		assert.Contains(t, diff, shown)
	}
	assert.Equal(t, "No changes.", redactedDiff("Dry run summary:\n...\nConfig diff:\n\nNo changes."))
	assert.Empty(t, redactedDiff("token: s3cret"))
}

func TestRedactedDiff_ShowsAValueOnlyInItsOwnForm(t *testing.T) {
	digest := "@sha256:" + strings.Repeat("0a", 32)
	for entry, shows := range map[string]bool{
		"hostname: talos-cp-1":                  true,
		"image: ghcr.io/org/installer:v1.13.4":  true,
		"image: registry:5000/app/x:1" + digest: true,
		"mtu: 1500":                             true,
		"enabled: true":                         true,
		"timeout: 1m30s":                        true,
		"address: 10.0.0.2/24":                  true,
		"gateway: fd00::1":                      true,
		"hostname: Passw0rd!":                   false,
		"image: user:s3cret@registry.example/x": false,
		"image: https://u:s3cret@host/x":        false,
		"image: s3cret":                         false,
		"mtu: s3cret":                           false,
		"timeout: s3cret":                       false,
		"address: s3cret":                       false,
		"enabled: s3cret":                       false,
		"pin: 123456":                           false,
		"password: true":                        false,
		"disk: /dev/s3cret":                     false,
		"kind: s3cret":                          false,
	} {
		name, value, _ := strings.Cut(entry, ": ")
		want := name + ": <hidden>"
		if shows {
			want = name + ": " + value
		}
		assert.Equal(t, "@@ -1 +1 @@\n+"+want, redactedDiff("Config diff:\n@@ -1 +1 @@\n+"+entry))
	}
}
