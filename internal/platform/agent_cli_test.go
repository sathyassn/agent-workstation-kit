package platform

import "testing"

func TestRegisteredAgentCLIsReadsSchemaModelAuth(t *testing.T) {
	t.Parallel()
	clis := RegisteredAgentCLIs()
	if len(clis) < 3 {
		t.Fatalf("RegisteredAgentCLIs() = %v, want at least 3 registered tools from schema/profile.toml", clis)
	}
	for _, cli := range clis {
		if !MatchesAgentCLI(cli, clis) {
			t.Errorf("MatchesAgentCLI(%q) = false, want true", cli)
		}
		if !MatchesAgentCLI(cli+"-v2", clis) {
			t.Errorf("MatchesAgentCLI(%q) = false, want true", cli+"-v2")
		}
	}
	if MatchesAgentCLI("gnome-shell", clis) || MatchesAgentCLI("", clis) {
		t.Errorf("MatchesAgentCLI falsely matched non-agent process")
	}
}
