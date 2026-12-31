package main

import (
	"reflect"
	"testing"

	"github.com/iodesystems/raglit"
)

// The full strategy block — Descend, Tile, Hint, budgets, AutoDescend,
// When clauses, Render — must reach the worker whole, per index, the
// same way the Render policy alone did. Asserted through buildWorker
// (models() then the per-index override, then NewWorker), not by
// constructing Models by hand: a field dropped in either hop fails
// here, and the zero-value case proves a config with no strategies
// block carries nothing, so descent stays off by default.
func TestModelsCarriesStrategyBlockAndZeroValueIsUnchanged(t *testing.T) {
	const homeConfig = `{
  "project": "t",
  "ocr": {
    "cheap_engine": "tesseract",
    "strategy": "flat",
    "strategies": {
      "flat": {
        "descend": 1,
        "hint": "flat hint",
        "render": {"base_dpi": 150}
      },
      "survey": {
        "descend": 2,
        "tile": true,
        "hint": "monument calls",
        "max_calls": 40,
        "max_children": 3,
        "max_transforms": 12,
        "max_escalations": 2,
        "min_region_in": 1.5,
        "auto_descend": true,
        "render": {"base_dpi": 350, "max_dpi": 900},
        "when": [
          {"low_resolution": true, "policy": {"descend": 3, "tile": true, "hint": "low-resolution sheet"}}
        ]
      }
    }
  },
  "indexes": {
    "records": {"ocr_strategy": "survey"},
    "correspondence": {}
  }
}`
	home := strategyHome(t, homeConfig)

	wantSurvey := raglit.StrategyConfig{
		Descend: 2, Tile: true, Hint: "monument calls",
		MaxCalls: 40, MaxChildren: 3, MaxTransforms: 12, MaxEscalations: 2,
		MinRegionIn: 1.5, AutoDescend: true,
		Render: raglit.RenderPolicy{BaseDPI: 350, MaxDPI: 900},
		When: []raglit.StrategyWhenClause{{
			LowResolution: true,
			Policy:        raglit.StrategyPolicy{Descend: 3, Tile: true, Hint: "low-resolution sheet"},
		}},
	}
	if got := buildWorkerFor(t, home, "records").Strategy; !reflect.DeepEqual(got, wantSurvey) {
		t.Errorf("records Strategy = %+v, want the survey block whole: %+v", got, wantSurvey)
	}

	// An index naming no strategy keeps the project default, block and
	// all — not a neighbour's choice, and not zero.
	wantFlat := raglit.StrategyConfig{
		Descend: 1, Hint: "flat hint",
		Render: raglit.RenderPolicy{BaseDPI: 150},
	}
	if got := buildWorkerFor(t, home, "correspondence").Strategy; !reflect.DeepEqual(got, wantFlat) {
		t.Errorf("correspondence Strategy = %+v, want project default flat: %+v", got, wantFlat)
	}

	// Absence: no strategies block (the live default) → the zero block
	// on the worker, so ingest behaves exactly as before.
	plain := strategyHome(t, `{"project":"t","ocr":{"cheap_engine":"tesseract"},"indexes":{"records":{}}}`)
	w := buildWorkerFor(t, plain, "records")
	if got := w.Strategy; !reflect.DeepEqual(got, raglit.StrategyConfig{}) {
		t.Errorf("no-strategies-block Strategy = %+v, want zero", got)
	}
	if w.OCR != nil && w.OCR.Strategy != "" {
		t.Errorf("no-strategies-block OCR.Strategy = %q, want empty", w.OCR.Strategy)
	}
}
