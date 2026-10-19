package bridge

import (
	"bytes"
	"encoding/binary"
	"testing"
)

func safetensorsWith(header string) *bytes.Reader {
	b := binary.LittleEndian.AppendUint64(nil, uint64(len(header)))
	return bytes.NewReader(append(b, header...))
}

// A safetensors projector is told by its own header, whatever its name.
func TestASafetensorsProjectorIsToldByItsHeader(t *testing.T) {
	if !projectorHeader(safetensorsWith(`{"__metadata__":{"type":"mmproj"}}`)) {
		t.Fatal("a safetensors file whose header states mmproj is no projector")
	}
	if !projectorHeader(safetensorsWith(`{"__metadata__":{"architecture":"clip"}}`)) {
		t.Fatal("a safetensors file whose header states clip is no projector")
	}
	if projectorHeader(safetensorsWith(`{"__metadata__":{"architecture":"llama"}}`)) {
		t.Fatal("a safetensors language model is taken for a projector")
	}
}
