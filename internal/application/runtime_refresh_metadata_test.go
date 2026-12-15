package app

import (
	"testing"

	"aurora/configuration"
	"aurora/internal/core"
)

func TestKeepDeclaredModelMetadata(t *testing.T) {
	ctx := 200000
	base := []config.RawProviderModel{
		{ID: "m1", Metadata: &core.ModelMetadata{ContextWindow: &ctx}},
		{ID: "m2"},
	}
	override := []config.RawProviderModel{{ID: "m1"}, {ID: "m3"}}

	out := keepDeclaredModelMetadata(base, override)
	if len(out) != 2 {
		t.Fatalf("got %d entries, want 2", len(out))
	}
	if out[0].Metadata == nil || out[0].Metadata.ContextWindow == nil {
		t.Fatalf("declared metadata lost for m1: %+v", out[0])
	}
	if *out[0].Metadata.ContextWindow != ctx {
		t.Fatalf("context window = %d, want %d", *out[0].Metadata.ContextWindow, ctx)
	}
	if out[1].ID != "m3" || out[1].Metadata != nil {
		t.Fatalf("unknown model got metadata: %+v", out[1])
	}

	// An override without models keeps the declared list as-is.
	if got := keepDeclaredModelMetadata(base, nil); len(got) != len(base) {
		t.Fatalf("empty override should keep base list, got %d", len(got))
	}
	// No declared metadata: the override passes through untouched.
	if got := keepDeclaredModelMetadata(nil, override); len(got) != len(override) {
		t.Fatalf("no base should pass override through, got %d", len(got))
	}
}
