// Copyright IBM Corp. 2013, 2026
// SPDX-License-Identifier: MPL-2.0

package adapter

import (
	"bufio"
	"bytes"
	"io"
	"strings"
	"testing"

	packersdk "github.com/hashicorp/packer-plugin-sdk/packer"
)

func TestSCPUploadFileNameWithSpaces(t *testing.T) {
	comm := new(packersdk.MockCommunicator)
	state := &scpUploadState{target: "/tmp/dest", targetIsDir: true, comm: comm}

	in := bufio.NewReader(strings.NewReader("C0644 5 example file with spaces\nhello\x00"))
	if err := state.Protocol(in, io.Discard); err != nil {
		t.Fatalf("unexpected error: %s", err)
	}

	if want := "/tmp/dest/example file with spaces"; comm.UploadPath != want {
		t.Errorf("upload path: got %q, want %q", comm.UploadPath, want)
	}
	if !bytes.Equal([]byte(comm.UploadData), []byte("hello")) {
		t.Errorf("upload data: got %q", comm.UploadData)
	}
}
