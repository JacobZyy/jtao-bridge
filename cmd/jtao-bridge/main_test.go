package main

import (
	"bytes"
	"testing"

	"github.com/JacobZyy/jtao-bridge/internal/server"
)

func TestVersionPrintsCommit(t *testing.T) {
	original := server.Commit
	t.Cleanup(func() { server.Commit = original })
	const commit = "0123456789abcdef0123456789abcdef01234567"
	server.Commit = commit

	var out bytes.Buffer
	cmd := newRootCommand(nil)
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"version"})
	if err := cmd.ExecuteContext(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got, want := out.String(), commit+"\n"; got != want {
		t.Fatalf("version output = %q, want %q", got, want)
	}
}
