package graphartifact

import "testing"

func TestChannelRelationshipLabels(t *testing.T) {
	for name, want := range map[string][2]string{
		"sends":    {"sends on", "sent on by"},
		"receives": {"receives on", "received on by"},
	} {
		r, ok := ParseRelationship(name)
		if !ok || r.Outgoing != want[0] || r.Incoming != want[1] {
			t.Fatalf("%s labels=%q/%q ok=%v", name, r.Outgoing, r.Incoming, ok)
		}
	}
}
