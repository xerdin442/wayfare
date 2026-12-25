package util

import "testing"

func TestCompareDummyPassword_InitialisesHash(t *testing.T) {
	CompareDummyPassword("anything")
	if len(dummyHash) == 0 {
		t.Fatal("expected the dummy bcrypt hash to be generated")
	}
}
