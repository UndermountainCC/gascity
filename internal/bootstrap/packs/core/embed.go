// Package core embeds the core bootstrap pack for bundling into the gc
// binary. The same content is also reachable through the bootstrap's global
// packs/** embed, but exposing a dedicated PackFS lets cmd/gc's per-city
// MaterializeBuiltinPacks pipeline handle core uniformly with bd, dolt,
// and gastown.
package core

import "embed"

// PackFS contains the core pack files.
//
//go:embed pack.toml all:agents all:assets doctor formulas orders all:overlay skills all:template-fragments
var PackFS embed.FS

// WorkHoldJQ is the jq program that defines when a ready bead is held. The
// work-nudge scripts load it from the materialized pack; gc evaluates this copy
// when it delivers a queued work notice.
//
//go:embed assets/scripts/work_hold.jq
var WorkHoldJQ string
