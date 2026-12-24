package media

import "testing"

// A directory that does not hold a tag has no values for it: the call returns.
// This file sorts first, so this is what fails before any picture that lacks a
// tag reaches the same line.
func TestAnAbsentTagHasNoValues(t *testing.T) {
	defer func() {
		if recover() != nil {
			t.Error("values of an absent tag did not return")
		}
	}()
	if v := (ifd{}).values(nil, 0, tagBitsPerSample, 16); v != nil {
		t.Errorf("absent tag: %v", v)
	}
}
