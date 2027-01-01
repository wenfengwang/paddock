// SPDX-License-Identifier: AGPL-3.0-only

package ids

import (
	"strings"
	"testing"
)

func TestNew(t *testing.T) {
	a, b := New("agt"), New("agt")
	if !Valid("agt", a) || !Valid("agt", b) || a == b || a[:14] > b[:14] {
		t.Fatalf("New = %q, %q; want distinct valid agt TypeIDs, the second no older to the millisecond", a, b)
	}
	if len(a) != len("agt_")+26 || strings.ToLower(a) != a {
		t.Fatalf("New = %q; want agt_ and 26 lowercase characters", a)
	}
}

func TestInAnAgent(t *testing.T) {
	agent, other := New("agt"), New("agt")
	id, later := New("evt"), New("evt")
	in := In(agent, id)
	if !Valid("evt", in) || in == id || in != In(agent, id) || in == In(other, id) || in == In(agent, later) {
		t.Fatalf("In(%q, %q) = %q; want an evt id that only these two give", agent, id, in)
	}
	if in[:14] != id[:14] {
		t.Fatalf("In(%q, %q) = %q; want one as old", agent, id, in)
	}
	for _, id := range []string{"evt_", "evt_1", "evt_01JD8X3Q5Z7K9M2N4P6R8T0V3Y"} {
		if in := In(agent, id); !Valid("evt", in) || in != In(agent, id) || in == In(other, id) {
			t.Errorf("In(%q, %q) = %q; want an evt id", agent, id, in)
		}
	}
	for _, id := range []string{"", "cron", "A B_c"} {
		if in := In(agent, id); in != id {
			t.Errorf("In(%q, %q) = %q; want what is no id as it is", agent, id, in)
		}
	}
}

func TestValidSpecVectors(t *testing.T) {
	for _, id := range []string{
		"prefix_00000000000000000000000000",
		"prefix_0000000000000000000000000g",
		"prefix_7zzzzzzzzzzzzzzzzzzzzzzzzz",
		"prefix_0123456789abcdefghjkmnpqrs",
		"prefix_01h455vb4pex5vsknk084sn02q",
	} {
		if !Valid("prefix", id) {
			t.Errorf("Valid(%q) = false", id)
		}
	}
}

func TestInvalid(t *testing.T) {
	for _, id := range []string{
		"", "prefix_", "_00000000000000000000000000", "PREFIX_00000000000000000000000000",
		"prefix_1234567890123456789012345", "prefix_123456789012345678901234567",
		"prefix_1234567890123456789012345 ", "prefix_0123456789ABCDEFGHJKMNPQRS",
		"prefix_123456789-123456789-123456", "prefix_ooooooiiiiiiuuuuuuulllllll",
		"prefix_i23456789ol23456789oi23456", "prefix_8zzzzzzzzzzzzzzzzzzzzzzzzz",
		"prefix__00000000000000000000000000", "other_01h455vb4pex5vsknk084sn02q",
		"prefix_0192f0c83a4b7c5d8e6f0a1b2c3d4e5f", "01h455vb4pex5vsknk084sn02q",
	} {
		if Valid("prefix", id) {
			t.Errorf("Valid(%q) = true", id)
		}
	}
}

func TestULIDsAreTypeIDs(t *testing.T) {
	if !Valid("agt", "agt_01jd8x3q5z7k9m2n4p6r8t0v3y") {
		t.Fatal("a ULID-based ID is not valid")
	}
}
