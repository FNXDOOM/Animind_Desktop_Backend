package sharing

import (
	"strings"
	"testing"
)

func TestCodesAreNormalizedAndHashed(t *testing.T) {
	code := "anm-abcd-2345"
	want := HashCode("ANMABCD2345")
	if got := HashCode(code); got != want {
		t.Fatalf("hash = %q, want %q", got, want)
	}
	if HashCode(" ANM-ABCD-2345 ") != want {
		t.Fatal("whitespace and punctuation must not change a code's digest")
	}
	if strings.Contains(want, "ANM") {
		t.Fatal("the stored hash must not contain the code")
	}
}

func TestNewCodesHaveExpectedShapeAndEntropy(t *testing.T) {
	seen := make(map[string]bool)
	for i := 0; i < 200; i++ {
		invite, err := NewInvitationCode()
		if err != nil {
			t.Fatalf("NewInvitationCode: %v", err)
		}
		if !strings.HasPrefix(invite, "ANM-") || len(invite) != 13 || invite[8] != '-' {
			t.Fatalf("unexpected invitation code %q", invite)
		}
		if seen[invite] {
			t.Fatalf("duplicate invitation code %q", invite)
		}
		seen[invite] = true

		friend, err := NewFriendCode()
		if err != nil {
			t.Fatalf("NewFriendCode: %v", err)
		}
		if !strings.HasPrefix(friend, "FR-") || len(friend) != 11 {
			t.Fatalf("unexpected friend code %q", friend)
		}
	}
}
