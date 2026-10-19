package bridge

import (
	"archive/zip"
	"fmt"

	"github.com/openabstractions/abstraction-provider-kit/go/modelfiles"
)

// Extent is the extent the provider kit fills a memory section from, for an
// object bound as a file, a region or a DEFLATE member (inference
// CONTRACT.md INF-MS1; MODELBRIDGE-L19). Any other binding fills no section.
func (b ObjectBinding) Extent() (modelfiles.Extent, error) {
	switch {
	case b.Kind == BindFile:
		return modelfiles.Extent{Path: b.Path, Packed: b.Length, Length: b.Length, Method: zip.Store}, nil
	case b.Kind == BindRegion:
		return modelfiles.Extent{Path: b.Path, Offset: b.Offset, Packed: b.Length, Length: b.Length, Method: zip.Store}, nil
	case b.Kind == BindCompressed && b.Method == "deflate":
		return modelfiles.Extent{Path: b.Path, Offset: b.Offset, Packed: b.Packed, Length: b.Length, Method: zip.Deflate, CRC32: b.CRC32}, nil
	}
	return modelfiles.Extent{}, fmt.Errorf("a %s binding (method %q) fills no memory section", b.Kind, b.Method)
}
