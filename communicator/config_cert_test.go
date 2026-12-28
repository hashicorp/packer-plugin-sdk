// Copyright IBM Corp. 2013, 2026
// SPDX-License-Identifier: MPL-2.0

package communicator

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestConfigPrepare_certificateFileExpandError(t *testing.T) {
	key := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(key, []byte("not a key"), 0600); err != nil {
		t.Fatal(err)
	}

	c := &Config{
		Type: "ssh",
		SSH: SSH{
			SSHUsername:        "root",
			SSHPrivateKeyFile:  key,
			SSHCertificateFile: "~packer-no-such-user/cert.pub",
		},
	}

	for _, err := range c.Prepare(testContext(t)) {
		msg := err.Error()
		if strings.HasPrefix(msg, "invalid identity certificate:") {
			if !strings.Contains(msg, "packer-no-such-user") {
				t.Fatalf("error does not include the cause: %q", msg)
			}
			return
		}
	}
	t.Fatal("expected an invalid identity certificate error")
}
