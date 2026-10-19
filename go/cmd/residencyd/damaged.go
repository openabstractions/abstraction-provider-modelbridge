package main

import (
	"log/slog"

	"github.com/openabstractions/abstraction-provider-kit/go/modelpack"
	"github.com/openabstractions/abstraction-provider-kit/go/residency"
)

// markDamaged marks the file a proof found other bytes in as damaged in
// OA's model catalogue. The runtime, which settles the catalogue, tells the
// person and fetches the model again; residencyd leaves the file where it
// is. A part that is not its whole stored file is no plain representation,
// and the line says so.
func markDamaged(catalogue *modelpack.Catalogue, logger *slog.Logger, model string, p residency.Part) {
	if catalogue == nil {
		logger.Warn("a disproved model file is not marked damaged: residencyd has no model store", "model", model, "role", p.Role, "path", p.Extent.Path)
		return
	}
	if p.Extent.Offset != 0 || p.Extent.Method != 0 {
		logger.Warn("a disproved model part is no whole file, so no file is marked damaged", "model", model, "role", p.Role, "path", p.Extent.Path)
		return
	}
	if err := catalogue.MarkPlainDamaged(p.Extent.Path, p.Digest, p.Length); err != nil {
		logger.Warn("a disproved model file could not be marked damaged", "model", model, "role", p.Role, "path", p.Extent.Path, "error", err)
		return
	}
	logger.Warn("a disproved model file is marked damaged for the runtime to answer", "model", model, "role", p.Role, "path", p.Extent.Path)
}
