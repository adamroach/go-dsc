package protocol

import (
	"bytes"
	"os"
	"testing"

	"github.com/adamroach/go-dsc/internal/protocolgen"
)

// TestGeneratedCodeIsCurrent fails when messages.spec has changed without
// running `go generate ./protocol` (or `make generate`).
func TestGeneratedCodeIsCurrent(t *testing.T) {
	spec, err := os.Open("messages.spec")
	if err != nil {
		t.Fatal(err)
	}
	defer spec.Close()
	msgs, err := protocolgen.Parse(spec)
	if err != nil {
		t.Fatal(err)
	}
	want, err := protocolgen.Generate(msgs)
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile("messages_gen.go")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatal("messages_gen.go is stale: run `make generate`")
	}
}
