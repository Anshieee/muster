package kit

import (
	"reflect"
	"testing"
)

func TestGrantSet(t *testing.T) {
	s := NewGrantSet([]string{"read", "create", "send", "close", "read"})
	if !s.Has(GrantRead) || !s.Has(GrantClose) {
		t.Fatalf("held grant not found: %v", s)
	}
	if s.Has(GrantRecord) {
		t.Fatalf("unheld grant found")
	}
	missing := s.Missing(GrantRead, GrantRecord, GrantRecord, GrantEffort)
	want := []Grant{GrantRecord, GrantEffort}
	if !reflect.DeepEqual(missing, want) {
		t.Fatalf("Missing = %v, want %v", missing, want)
	}
}

func TestCoreGrants(t *testing.T) {
	if len(CoreGrants) != 4 {
		t.Fatalf("core grants = %v", CoreGrants)
	}
	have := NewGrantSet(nil)
	if got := have.Missing(CoreGrants...); len(got) != 4 {
		t.Fatalf("empty set missing = %v", got)
	}
}
