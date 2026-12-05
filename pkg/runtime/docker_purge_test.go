package runtime

import "testing"

func TestAgentdVolumeLabels(t *testing.T) {
	for inspected, want := range map[string]bool{
		`{"agentruntime.session_id":"s1"}`:       true,
		`{"agentruntime.portable_state":"true"}`: true,
		`{"agentruntime.session_id":"s2"}`:       false,
		`{}`:                                     false,
		`null`:                                   false,
		"{\"com.example\":\"x\"}\n":              false,
		`not json`:                               false,
	} {
		if got := agentdVolumeLabels(inspected, "s1"); got != want {
			t.Errorf("%s = %v, want %v", inspected, got, want)
		}
	}
}
