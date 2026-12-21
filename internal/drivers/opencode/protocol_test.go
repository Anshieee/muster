package opencode

import "testing"

func TestWireForVersion(t *testing.T) {
	cases := []struct {
		name string
		v    semver
		want wireProtocol
	}{
		{"1.19.6", semver{major: 1, minor: 19, patch: 6, set: true}, wire1},
		{"1.19.4 the floor", semver{major: 1, minor: 19, patch: 4, set: true}, wire1},
		{"2.0.0", semver{major: 2, set: true}, wire2},
		{"2.6.6", semver{major: 2, minor: 6, patch: 6, set: true}, wire2},
		{"3.0.0 is still at least 2.x", semver{major: 3, set: true}, wire2},
		{"a version that could not be read", semver{}, wire1},
	}
	for _, c := range cases {
		if got := wireForVersion(c.v); got != c.want {
			t.Errorf("%s: wireForVersion = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestWireProtocol_String(t *testing.T) {
	if got := wire1.String(); got != "1.x" {
		t.Errorf("wire1.String() = %q, want %q", got, "1.x")
	}
	if got := wire2.String(); got != "2.x" {
		t.Errorf("wire2.String() = %q, want %q", got, "2.x")
	}
}

func TestWireRecordName_RoundTripsAndDefaultsToWire1(t *testing.T) {
	if got := wireFromRecordName(wire1.wireRecordName()); got != wire1 {
		t.Errorf("wire1 record round trip = %v, want wire1", got)
	}
	if got := wireFromRecordName(wire2.wireRecordName()); got != wire2 {
		t.Errorf("wire2 record round trip = %v, want wire2", got)
	}
	// A record from before the field existed carries nothing, and reads as the
	// 1.x line every session created before #696 ran on.
	if got := wireFromRecordName(""); got != wire1 {
		t.Errorf("an empty record name = %v, want wire1", got)
	}
	if got := wireFromRecordName("something else"); got != wire1 {
		t.Errorf("an unknown record name = %v, want wire1", got)
	}
	if wire1.wireRecordName() != wire1RecordName || wire2.wireRecordName() != wire2RecordName {
		t.Errorf("record names drifted: %q, %q", wire1.wireRecordName(), wire2.wireRecordName())
	}
}

func TestUsernameForWire(t *testing.T) {
	// The 1.x line presents whatever name the driver was built with — the
	// default here, but a WithCredential name in general.
	if got := usernameForWire(wire1, defaultUsername); got != defaultUsername {
		t.Errorf("wire1 username = %q, want %q", got, defaultUsername)
	}
	if got := usernameForWire(wire1, "someone else"); got != "someone else" {
		t.Errorf("wire1 username with a configured name = %q, want %q", got, "someone else")
	}
	// The 2.x line always presents the one name it accepts, whatever the
	// driver was built with.
	if got := usernameForWire(wire2, defaultUsername); got != wire2Username {
		t.Errorf("wire2 username = %q, want %q", got, wire2Username)
	}
	if got := usernameForWire(wire2, "someone else"); got != wire2Username {
		t.Errorf("wire2 username with a configured name = %q, want %q", got, wire2Username)
	}
}
