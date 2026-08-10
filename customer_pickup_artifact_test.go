package main

import (
	"encoding/json"
	"testing"
)

func TestPickupSub2ArtifactMetadata(t *testing.T) {
	if got := pickupArtifactFilename("sub2_bundle_v1"); got != "sub2.json" {
		t.Fatalf("sub2 filename = %q", got)
	}
	if got := pickupArtifactFormat("sub2_bundle_v1"); got != "sub2_bundle_v1" {
		t.Fatalf("sub2 format = %q", got)
	}
	if got := pickupArtifactFilename("cpa_zip_v1"); got != pickupArtifactFile {
		t.Fatalf("fallback filename = %q", got)
	}
}

func TestWorkspaceFromSub2Account(t *testing.T) {
	workspaceID := "workspace-artifact"
	raw, err := json.Marshal(map[string]any{
		"credentials": map[string]any{
			"access_token": testToken(t, "artifact@example.test", workspaceID),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := workspaceFromSub2Account(raw)
	if err != nil || got != workspaceID {
		t.Fatalf("workspace = %q, err=%v", got, err)
	}
	if _, err := workspaceFromSub2Account(json.RawMessage(`{"credentials":{}}`)); err == nil {
		t.Fatal("account without access token was accepted")
	}
}
