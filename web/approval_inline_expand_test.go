package web

import (
	"os/exec"
	"testing"
)

func TestApprovalInlineExpandHTMLArtifacts(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	if out, err := exec.Command(node, "approval_inline_expand_test.js", appBundlePath(t)).CombinedOutput(); err != nil {
		t.Fatalf("approval inline expand: %v\n%s", err, out)
	}
}
