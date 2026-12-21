package engine

import (
	"encoding/json"
	"testing"

	"agentflow/internal/domain"
)

func TestArtifactContractInlineExpandRoundTripAndMerge(t *testing.T) {
	raw, err := json.Marshal(domain.ArtifactContract{
		Name:         "decision-flow",
		Path:         "decision-flow.html",
		MediaType:    "text/html",
		Required:     true,
		InlineExpand: true,
	})
	if err != nil {
		t.Fatalf("marshal artifact contract: %v", err)
	}
	var decoded domain.ArtifactContract
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal artifact contract: %v", err)
	}
	if !decoded.InlineExpand {
		t.Fatalf("expected InlineExpand=true after JSON roundtrip, got %+v", decoded)
	}

	merged := mergeArtifactContracts(
		[]domain.ArtifactContract{{Name: "decision-flow", Path: "decision-flow.html", MediaType: "text/html", Required: true}},
		[]domain.ArtifactContract{{Name: "decision-flow", Path: "decision-flow.html", MediaType: "text/html", Required: true, InlineExpand: true}},
	)
	if len(merged) != 1 || !merged[0].InlineExpand {
		t.Fatalf("expected node contract InlineExpand=true to be preserved in merge, got %+v", merged)
	}
}
